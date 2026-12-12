package provider

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// These tests drive a real terraform or tofu binary (TF_ACC_TERRAFORM_PATH)
// against the fake API. Each resource.Test also fails when a plan right after
// an apply is not empty. `make testacc` runs them on both engines.

var factories = map[string]func() (tfprotov6.ProviderServer, error){
	"togglebox": providerserver.NewProtocol6WithError(New("test")()),
}

func TestMain(m *testing.M) {
	pollInterval = 5 * time.Millisecond
	os.Exit(m.Run())
}

func (f *fakeAPI) config(body string) string {
	return fmt.Sprintf("provider \"togglebox\" {\n  url        = %q\n  token      = \"tbpat_test\"\n  service_id = 10\n}\n%s", f.URL, body)
}

func (f *fakeAPI) destroyed(*terraform.State) error { return f.empty() }

// importID builds "<service>/<attr>/<attr>..." from a resource in state.
func importID(name string, attrs ...string) resource.ImportStateIdFunc {
	return func(s *terraform.State) (string, error) {
		rs, ok := s.RootModule().Resources[name]
		if !ok {
			return "", fmt.Errorf("%s is not in state", name)
		}
		id := rs.Primary.Attributes["service_id"]
		for _, a := range attrs {
			id += "/" + rs.Primary.Attributes[a]
		}
		return id, nil
	}
}

func importStep(name, identifier string, ignore []string, attrs ...string) resource.TestStep {
	return resource.TestStep{
		ResourceName: name, ImportState: true, ImportStateVerify: true,
		ImportStateIdFunc: importID(name, attrs...), ImportStateVerifyIdentifierAttribute: identifier, ImportStateVerifyIgnore: ignore,
	}
}

const vmConfig = `
resource "togglebox_vm" "web" {
  hostname       = %q
  template_id    = 288
  cpu            = %d
  memory         = %d
  disk_size      = %d
  network_ids    = [0, 7]
  ssh_public_key = "ssh-ed25519 AAAA test"
  boot_context   = { START_SCRIPT_BASE64 = "dHJ1ZQ==" }
}
`

func TestAccVM(t *testing.T) {
	f := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{
			{
				Config: f.config(fmt.Sprintf(vmConfig, "web-1", 1, 1, 10)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("togglebox_vm.web", "external_ref", "terraform:web-1"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "name", "web-1"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "nics.#", "2"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "nics.1.network_id", "7"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "tags.#", "2"), // assigned by the platform
				),
			},
			importStep("togglebox_vm.web", "id", []string{"ssh_public_key", "boot_context", "timeouts"}, "id"),
			{ // everything here changes in place: same VM ID
				Config: f.config(fmt.Sprintf(vmConfig, "web-2", 2, 4, 20)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("togglebox_vm.web", "id", "101"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "name", "web-2"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "external_ref", "terraform:web-1"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "memory", "4"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "disk_size", "20"),
				),
			},
		},
	})
}

// Importing a VM leaves its write-only attributes empty. The next apply must
// record them from configuration, not replace the VM over them.
func TestAccVMImportThenApplyKeepsTheVM(t *testing.T) {
	f := newFakeAPI(t)
	f.seedVM(55, "unmarked")
	cfg := f.config(fmt.Sprintf(vmConfig, "web-1", 1, 1, 10))
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{
			{Config: cfg, ResourceName: "togglebox_vm.web", ImportState: true, ImportStatePersist: true, ImportStateId: "10/55"},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("togglebox_vm.web", "id", "55"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "ssh_public_key", "ssh-ed25519 AAAA test"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "external_ref", "unmarked"),
					func(*terraform.State) error {
						if n := f.count("vms"); n != 1 || f.next != 100 {
							return fmt.Errorf("the imported VM was replaced")
						}
						return nil
					},
				),
			},
		},
	})
}

// A create whose response is lost must be replayed with the same idempotency
// key, not sent again as a second VM.
func TestAccVMLostCreateResponse(t *testing.T) {
	f := newFakeAPI(t)
	f.dropCreateResponses = 2
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{{
			Config: f.config(fmt.Sprintf(vmConfig, "web-1", 1, 1, 10)),
			Check: func(*terraform.State) error {
				if n := f.count("vms"); n != 1 {
					return fmt.Errorf("%d VMs exist after a create with lost responses, want 1", n)
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				if f.dropCreateResponses != 0 {
					return fmt.Errorf("%d expected response drops did not occur", f.dropCreateResponses)
				}
				return nil
			},
		}},
	})
}

// An apply that died after the VM was created finds it by external_ref.
func TestAccVMAdoptsVMFromInterruptedApply(t *testing.T) {
	f := newFakeAPI(t)
	f.seedVM(55, "terraform:web-1")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{{
			Config: f.config(fmt.Sprintf(vmConfig, "web-1", 1, 1, 10)),
			Check:  resource.TestCheckResourceAttr("togglebox_vm.web", "id", "55"),
		}},
	})
}

// Destroy must not take a VM whose ownership marker no longer matches state.
func TestAccVMDestroyRefusedForForeignVM(t *testing.T) {
	f := newFakeAPI(t)
	cfg := f.config(fmt.Sprintf(vmConfig, "web-1", 1, 1, 10))
	setRef := func(ref string) func() {
		return func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, v := range f.vms {
				v.ref = ref
			}
		}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{
			{Config: cfg},
			{PreConfig: setRef("someone-else"), Config: cfg, Destroy: true, ExpectError: regexp.MustCompile("owner_mismatch")},
			{PreConfig: setRef("terraform:web-1"), Config: cfg},
		},
	})
}

func TestAccVMImportDestroyPreservesVolume(t *testing.T) {
	f := newFakeAPI(t)
	f.seedVM(55, "")
	f.vols[71] = map[string]any{"volume_id": 71, "name": "external", "persistent": true}
	f.vms[55].disks = append(f.vms[55].disks, map[string]any{"disk_id": 1, "image_id": 71, "size_gb": 1})
	cfg := f.config(fmt.Sprintf(vmConfig, "web-1", 1, 1, 10))
	setRef := func(ref string) func() {
		return func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.vms[55].ref = ref
		}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if f.count("vms") != 0 || f.count("vols") != 1 {
				return fmt.Errorf("expected the VM to be destroyed and its persistent volume kept")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: cfg, ResourceName: "togglebox_vm.web", ImportState: true, ImportStatePersist: true, ImportStateId: "10/55"},
			{PreConfig: setRef("another-owner"), Config: cfg, Destroy: true, ExpectError: regexp.MustCompile("VM ownership marker changed")},
			{PreConfig: setRef(""), Config: cfg, Destroy: true},
		},
	})
}

func TestAccVolumeAttachmentImportDestroyChecksPersistence(t *testing.T) {
	f := newFakeAPI(t)
	f.seedVM(55, "")
	f.vols[71] = map[string]any{"volume_id": 71, "name": "external", "persistent": false}
	f.vms[55].disks = append(f.vms[55].disks, map[string]any{"disk_id": 1, "image_id": 71, "size_gb": 1})
	cfg := f.config(`
resource "togglebox_volume_attachment" "data" {
  vm_id     = 55
  volume_id = 71
}
`)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.vms[55].disks) != 1 || f.vols[71] == nil {
				return fmt.Errorf("expected the disk to be detached and the persistent volume kept")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: cfg, ResourceName: "togglebox_volume_attachment.data", ImportState: true, ImportStatePersist: true, ImportStateId: "10/55/71"},
			{Config: cfg, Destroy: true, ExpectError: regexp.MustCompile("Volume is not persistent")},
			{Config: cfg, Destroy: true, PreConfig: func() {
				f.mu.Lock()
				defer f.mu.Unlock()
				if len(f.vms[55].disks) != 2 {
					t.Fatal("the provider attempted to detach the non-persistent disk")
				}
				f.vols[71]["persistent"] = true
			}},
		},
	})
}

const stackConfig = `
data "togglebox_templates" "os" {
  name = "dallas - debian 12"
}

resource "togglebox_ssh_key" "deploy" {
  name       = "deploy"
  public_key = "ssh-ed25519 AAAA deploy"
}

resource "togglebox_security_group" "web" {
  name = %[1]q
  rules = [
    { direction = "inbound", protocol = "TCP", port = %[2]q, source = "203.0.113.0/24" },
    { direction = "inbound", protocol = "ICMP", icmp_type = 8 },
    { direction = "outbound", protocol = "ALL" },
  ]
}

resource "togglebox_private_network" "backend" {
  name            = "backend"
  template_id     = 6
  network_address = "10.77.0.0"
  network_mask    = "255.255.255.0"
  gateway         = "10.77.0.1"
  dns             = %[3]q
}

resource "togglebox_vm" "web" {
  hostname    = "web"
  template_id = one(data.togglebox_templates.os.templates).id
  cpu         = 1
  memory      = 1
  network_ids = [0, togglebox_private_network.backend.id]
  tags        = ["web", %[1]q]
}

resource "togglebox_security_group_attachment" "web" {
  security_group_id = togglebox_security_group.web.id
  vm_id             = togglebox_vm.web.id
  nic_id            = togglebox_vm.web.nics[0].id
}

resource "togglebox_volume" "data" {
  name    = %[1]q
  size_gb = 2
  tags    = ["terraform"]
}

resource "togglebox_volume_attachment" "data" {
  volume_id = togglebox_volume.data.id
  vm_id     = togglebox_vm.web.id
}

resource "togglebox_floating_ip" "vip" {
  label      = %[1]q
  network_id = togglebox_private_network.backend.id
}

resource "togglebox_floating_ip_attachment" "vip" {
  floating_ip_id = togglebox_floating_ip.vip.id
  vm_id          = togglebox_vm.web.id
  nic_id         = togglebox_vm.web.nics[1].id
}

resource "togglebox_backup_schedule" "web" {
  vm_id       = togglebox_vm.web.id
  daily_count = %[4]d
  daily_hour  = 4
}

data "togglebox_private_networks" "all" {
  depends_on = [togglebox_private_network.backend]
}

data "togglebox_security_groups" "web" {
  name       = togglebox_security_group.web.name
  depends_on = [togglebox_security_group.web]
}
`

// The whole resource set together: create, import each one, update in place, destroy.
func TestAccStack(t *testing.T) {
	f := newFakeAPI(t)
	f.throttle = 2 // the first mutations are rate-limited and must be retried
	sameVM := func(s *terraform.State) error {
		if id := s.RootModule().Resources["togglebox_vm.web"].Primary.Attributes["id"]; f.count("vms") != 1 || f.vms[mustAtoi(id)] == nil {
			return fmt.Errorf("the update replaced the VM")
		}
		return nil
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{
			{
				Config: f.config(fmt.Sprintf(stackConfig, "one", "22", "9.9.9.9", 3)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("togglebox_vm.web", "template_id", "288"),
					resource.TestCheckResourceAttr("togglebox_vm.web", "tags.#", "2"),
					resource.TestCheckResourceAttr("togglebox_private_network.backend", "method", "static"),
					resource.TestCheckResourceAttrSet("togglebox_floating_ip.vip", "address"),
					resource.TestCheckResourceAttrSet("togglebox_volume_attachment.data", "disk_id"),
					resource.TestCheckResourceAttr("data.togglebox_private_networks.all", "networks.#", "1"),
					resource.TestCheckResourceAttr("data.togglebox_security_groups.web", "security_groups.#", "1"),
				),
			},
			importStep("togglebox_ssh_key.deploy", "name", nil, "name"),
			importStep("togglebox_security_group.web", "id", nil, "id"),
			importStep("togglebox_private_network.backend", "id", []string{"template_id"}, "id"),
			importStep("togglebox_volume.data", "id", nil, "id"),
			importStep("togglebox_floating_ip.vip", "id", nil, "id"),
			importStep("togglebox_volume_attachment.data", "volume_id", nil, "vm_id", "volume_id"),
			importStep("togglebox_floating_ip_attachment.vip", "floating_ip_id", nil, "floating_ip_id", "vm_id"),
			importStep("togglebox_security_group_attachment.web", "security_group_id", nil, "vm_id", "nic_id", "security_group_id"),
			importStep("togglebox_backup_schedule.web", "vm_id", nil, "vm_id"),
			{
				Config: f.config(fmt.Sprintf(stackConfig, "two", "2222", "1.1.1.1", 7)),
				Check: resource.ComposeAggregateTestCheckFunc(
					sameVM,
					resource.TestCheckResourceAttr("togglebox_volume.data", "name", "two"),
					resource.TestCheckResourceAttr("togglebox_floating_ip.vip", "label", "two"),
					resource.TestCheckResourceAttr("togglebox_private_network.backend", "dns", "1.1.1.1"),
					resource.TestCheckResourceAttr("togglebox_backup_schedule.web", "daily_count", "7"),
				),
			},
		},
	})
}

func mustAtoi(s string) int { n, _ := strconv.Atoi(s); return n }

// An object deleted outside Terraform is planned for re-creation, not reported as an error.
func TestAccRecreatesWhatWasDeletedOutside(t *testing.T) {
	f := newFakeAPI(t)
	cfg := f.config(`
resource "togglebox_volume" "data" {
  name    = "data"
  size_gb = 1
}
resource "togglebox_ssh_key" "deploy" {
  name       = "deploy"
  public_key = "ssh-ed25519 AAAA deploy"
}
resource "togglebox_security_group" "web" {
  name  = "web"
  rules = [{ direction = "outbound", protocol = "ALL" }]
}
`)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					clear(f.vols)
					clear(f.keys)
					clear(f.groups)
				},
				Config: cfg,
				Check: func(*terraform.State) error {
					if f.count("vols") != 1 || f.count("keys") != 1 || f.count("groups") != 1 {
						return fmt.Errorf("objects deleted outside Terraform were not re-created")
					}
					return nil
				},
			},
		},
	})
}

const sourceConfig = `
resource "togglebox_security_group" "web" {
  name  = "web"
  rules = [{ direction = "inbound", protocol = "TCP", port = "22", source = "203.0.113.7/24" }]
}
`

// A source changed outside Terraform is drift; the same addresses spelled
// another way are not.
func TestAccSecurityGroupSourceDrift(t *testing.T) {
	f := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{
			{Config: f.config(sourceConfig)},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					for _, g := range f.groups {
						g.rules[0]["ip"] = "198.51.100.0"
					}
				},
				Config: f.config(sourceConfig), PlanOnly: true, ExpectNonEmptyPlan: true,
			},
		},
	})
}

// An older API that omits sources does not make every source look changed.
func TestAccSecurityGroupSourceUnreadByOlderAPI(t *testing.T) {
	f := newFakeAPI(t)
	f.omitSources = true
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps:                    []resource.TestStep{{Config: f.config(sourceConfig)}},
	})
}

func TestAccMissingServiceID(t *testing.T) {
	f := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      fmt.Sprintf("provider \"togglebox\" {\n  url   = %q\n  token = \"tbpat_test\"\n}\nresource \"togglebox_volume\" \"data\" {\n  name    = \"data\"\n  size_gb = 1\n}\n", f.URL),
			ExpectError: regexp.MustCompile("Missing service ID"),
		}},
	})
}

// Renaming a VM in place keeps its original external_ref; a second VM with the
// old hostname must fail instead of adopting the first VM.
func TestAccVMDoesNotAdoptRenamedVM(t *testing.T) {
	f := newFakeAPI(t)
	two := `
resource "togglebox_vm" "a" {
  hostname    = %q
  template_id = 288
  cpu         = 1
  memory      = 1
  network_ids = [0]
}
`
	second := two + `
resource "togglebox_vm" "b" {
  hostname    = "web-1"
  template_id = 288
  cpu         = 1
  memory      = 1
  network_ids = [0]
}
`
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{
			{Config: f.config(fmt.Sprintf(two, "web-1"))},
			{Config: f.config(fmt.Sprintf(two, "web-2"))},
			{Config: f.config(fmt.Sprintf(second, "web-2")), ExpectError: regexp.MustCompile(`set a distinct\s+external_ref`)},
		},
	})
}

// Concurrent service-scoped creates share a collection version (security groups)
// or diff the list by name (volumes) and must be serialised per service.
func TestAccConcurrentServiceCreates(t *testing.T) {
	f := newFakeAPI(t)
	cfg := f.config(`
resource "togglebox_security_group" "a" {
  name  = "sg-a"
  rules = [{ direction = "outbound", protocol = "ALL" }]
}
resource "togglebox_security_group" "b" {
  name  = "sg-b"
  rules = [{ direction = "outbound", protocol = "ALL" }]
}
resource "togglebox_volume" "a" {
  name    = "shared"
  size_gb = 1
}
resource "togglebox_volume" "b" {
  name    = "shared"
  size_gb = 1
}
`)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             f.destroyed,
		Steps: []resource.TestStep{{
			Config: cfg,
			Check: func(s *terraform.State) error {
				a := s.RootModule().Resources["togglebox_volume.a"].Primary.Attributes["id"]
				b := s.RootModule().Resources["togglebox_volume.b"].Primary.Attributes["id"]
				if a == b {
					return fmt.Errorf("both volumes claimed ID %s", a)
				}
				if f.count("groups") != 2 || f.count("vols") != 2 {
					return fmt.Errorf("got %d groups and %d vols, want 2 each", f.count("groups"), f.count("vols"))
				}
				return nil
			},
		}},
	})
}

func TestRetryTransport(t *testing.T) {
	t.Run("retry wait exceeding per-attempt timeout succeeds and body remains readable", func(t *testing.T) {
		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			b, _ := io.ReadAll(r.Body)
			if string(b) != "payload" {
				t.Errorf("attempt %d body = %q, want payload", attempts, b)
			}
			if attempts == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			io.WriteString(w, "ok")
		}))
		defer srv.Close()

		// pollInterval is 5ms -> capped wait is 50ms, longer than the 25ms attempt timeout.
		client := &http.Client{Transport: retryTransport{next: srv.Client().Transport, timeout: 25 * time.Millisecond}}
		resp, err := client.Post(srv.URL, "text/plain", strings.NewReader("payload"))
		if err != nil {
			t.Fatalf("Post: %v", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || string(body) != "ok" || attempts != 2 {
			t.Fatalf("status=%d body=%q err=%v attempts=%d", resp.StatusCode, body, err, attempts)
		}
	})

	t.Run("a 503 is retried only for a deploy pause", func(t *testing.T) {
		for body, want := range map[string]int{`{"error_code":"admission_closed"}`: 2, "upstream timed out": 1} {
			attempts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts++; attempts == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					io.WriteString(w, body)
				}
			}))
			resp, err := (&http.Client{Transport: retryTransport{next: srv.Client().Transport}}).Post(srv.URL, "text/plain", strings.NewReader("x"))
			if err != nil {
				t.Fatalf("Post: %v", err)
			}
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			srv.Close()
			if attempts != want || (want == 1 && string(got) != body) {
				t.Fatalf("503 %q: %d attempts, want %d; body %q", body, attempts, want, got)
			}
		}
	})

	t.Run("long Retry-After returns 429 immediately without retrying", func(t *testing.T) {
		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, "rate limited")
		}))
		defer srv.Close()

		client := &http.Client{Transport: retryTransport{next: srv.Client().Transport, timeout: time.Second}}
		resp, err := client.Get(srv.URL)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || attempts != 1 {
			t.Fatalf("status=%d attempts=%d, want 429 after 1 attempt", resp.StatusCode, attempts)
		}
	})
}
