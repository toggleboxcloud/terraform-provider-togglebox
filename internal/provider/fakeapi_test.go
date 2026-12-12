package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeAPI is an in-memory User API for service 10. Its answers copy the shapes
// and quirks seen on the real API: string numbers, creates that return only an
// operation, security group changes answered "indeterminate", and reads of a
// missing object refused without an error code.
type fakeAPI struct {
	t   *testing.T
	mu  sync.Mutex
	URL string

	next    int
	vms     map[int]*fakeVM
	nets    map[int]map[string]any
	vols    map[int]map[string]any
	fips    map[int]map[string]any
	groups  map[int]*fakeGroup
	keys    map[string]string
	creates map[string]int // idempotency key -> VM
	busy    map[int]bool   // VMs with an action still running: the API refuses another
	done    map[int]bool   // destroyed VMs
	collVer int

	omitSources         bool // security group reads omit each rule's ip and size, like an older API
	dropCreateResponses int  // close the connection on this many VM create responses
	throttle            int  // answer this many mutations with HTTP 429 first
}

type fakeVM struct {
	id, cpu, memMB, template int
	name, hostname, ref      string
	tags                     []string
	nics                     []map[string]any
	disks                    []map[string]any
	backup                   map[string]any
	backupOn                 bool
}

type fakeGroup struct {
	name            string
	rules           []map[string]any
	version, rulesV int
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{
		t: t, next: 100, vms: map[int]*fakeVM{}, nets: map[int]map[string]any{}, vols: map[int]map[string]any{},
		busy: map[int]bool{}, done: map[int]bool{}, fips: map[int]map[string]any{}, groups: map[int]*fakeGroup{}, keys: map[string]string{}, creates: map[string]int{},
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

// seedVM adds a VM named web-1 that exists before the test starts.
func (f *fakeAPI) seedVM(id int, ref string) {
	f.vms[id] = &fakeVM{id: id, name: "web-1", hostname: "web-1", ref: ref, cpu: 1, memMB: 1024, template: 288, tags: []string{},
		nics: []map[string]any{
			{"NIC_ID": "0", "NETWORK_ID": "0", "IP": "10.0.0.5", "SECURITY_GROUPS": "0"},
			{"NIC_ID": "1", "NETWORK_ID": "7", "IP": "10.0.1.5", "SECURITY_GROUPS": "0"},
		},
		disks: []map[string]any{{"disk_id": 0, "image_id": 1, "size_gb": 10}}}
}

func (f *fakeAPI) id() int { f.next++; return f.next }

func (f *fakeAPI) count(what string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return map[string]int{"vms": len(f.vms), "nets": len(f.nets), "vols": len(f.vols), "fips": len(f.fips), "groups": len(f.groups), "keys": len(f.keys)}[what]
}

func (f *fakeAPI) empty() error {
	for _, what := range []string{"vms", "nets", "vols", "fips", "groups", "keys"} {
		if n := f.count(what); n != 0 {
			return fmt.Errorf("%d %s left behind", n, what)
		}
	}
	return nil
}

func (v *fakeVM) row() map[string]any {
	ips := []string{}
	for _, n := range v.nics {
		ips = append(ips, n["IP"].(string))
	}
	return map[string]any{
		"ID": strconv.Itoa(v.id), "NAME": v.name, "STATE": "3", "LCM_STATE": "3", "external_ref": v.ref,
		"hostname": v.hostname, "cpu": v.cpu, "memory": strconv.Itoa(v.memMB), "tags": v.tags, "ips": ips,
		"TEMPLATE": map[string]any{"TEMPLATE_ID": strconv.Itoa(v.template), "NIC": v.nics},
	}
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	path := strings.TrimPrefix(r.URL.Path, "/api/service/10")
	if path == r.URL.Path || r.Header.Get("Authorization") != "Bearer tbpat_test" {
		http.Error(w, `{"status":false,"error":["unauthorized"]}`, http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodPost && f.throttle > 0 {
		f.throttle--
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(map[string]any{"status": false, "error_code": "rate_limited", "error": []string{"slow down"}})
		return
	}
	seg := strings.Split(strings.Trim(path, "/"), "/")
	target := num(body["vm_id"])
	if seg[0] == "vm" {
		target, _ = strconv.Atoi(seg[1])
	}
	if r.Method == http.MethodPost && f.busy[target] && seg[len(seg)-1] != "destroy" {
		json.NewEncoder(w).Encode(map[string]any{"status": false, "outcome": "failed", "error": []string{},
			"message": "another operation is already running on this VM. Nothing was changed."})
		return
	}
	answer := f.route(w, r, seg, func(i int) int { n, _ := strconv.Atoi(seg[i]); return n }, body)
	if answer == nil {
		return // the handler wrote (or dropped) the response itself
	}
	if vmID, ok := answer["vmid"].(int); ok && answer["operation_id"] != nil {
		f.busy[vmID] = true // until its status is read as completed
	}
	if _, set := answer["status"]; !set {
		answer["status"] = true
	}
	json.NewEncoder(w).Encode(answer)
}

func refuse(code, msg string) map[string]any {
	out := map[string]any{"status": false, "error": []string{msg}}
	if code != "" {
		out["error_code"] = code
	}
	return out
}

func queued(op string, vmID ...int) map[string]any {
	out := map[string]any{"operation": op, "operation_id": "op-" + op, "execution_mode": "queue", "outcome": "accepted"}
	if len(vmID) > 0 {
		out["vmid"] = vmID[0]
	}
	return out
}

func num(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case string:
		i, _ := strconv.Atoi(n)
		return i
	}
	return 0
}

func values[K comparable, V any](m map[K]V, row func(K, V) any) []any {
	out := []any{}
	for k, v := range m {
		out = append(out, row(k, v))
	}
	return out
}

func (f *fakeAPI) route(w http.ResponseWriter, r *http.Request, seg []string, id func(int) int, body map[string]any) map[string]any {
	post := r.Method == http.MethodPost
	last := seg[len(seg)-1]
	switch seg[0] {
	case "operation-status":
		switch op := r.URL.Query().Get("operation"); op {
		case "vm_create", "vm_destroy", "volume_create", "volume_delete", "floating_ip_allocate", "floating_ip_release":
			return map[string]any{"operation_status": "completed", "destination_vmid": f.creates[r.URL.Query().Get("operation_id")]}
		default: // VM actions publish status on the VM only
			return refuse("", "The requested operation does not publish status on this endpoint.")
		}

	case "template-selector":
		return map[string]any{"selector": map[string]any{"templates": []any{
			map[string]any{"id": 288, "name": "Dallas - Debian 12", "location": "Dallas", "type": "OS"},
			map[string]any{"id": 325, "name": "Philadelphia - AlmaLinux 10", "location": "Philadelphia", "type": "OS"},
		}}}

	case "vms":
		if !post {
			rows := map[string]any{} // unfiltered lists are keyed by ID, as PHP sends them
			list := []any{}
			ref, filtered := r.URL.Query()["external_ref"]
			for _, v := range f.vms {
				if !filtered || v.ref == ref[0] {
					rows[strconv.Itoa(v.id)] = v.row()
					list = append(list, v.row())
				}
			}
			if filtered {
				return map[string]any{"vms": list}
			}
			return map[string]any{"vms": rows}
		}
		key, _ := body["idempotency_key"].(string)
		opID := "vmprov_" + key
		if _, replay := f.creates[opID]; !replay {
			for _, v := range f.vms {
				if v.hostname == body["hostname"] {
					return refuse("invalid_input", "hostname is taken")
				}
			}
			nets, _ := body["network_ids"].([]any)
			if len(nets) == 0 {
				return refuse("invalid_input", "network_ids is required")
			}
			v := &fakeVM{id: f.id(), cpu: num(body["cpu"]), memMB: num(body["memory"]) * 1024, template: num(body["template_id"]),
				hostname: body["hostname"].(string), tags: []string{"Dallas", "Linux"}}
			v.name, v.ref = v.hostname, fmt.Sprint(body["external_ref"])
			for i, n := range nets {
				sgs := "0"
				if sg, ok := body["sg"]; ok {
					sgs = fmt.Sprintf("0,%d", num(sg))
				}
				v.nics = append(v.nics, map[string]any{"NIC_ID": strconv.Itoa(i), "NETWORK_ID": strconv.Itoa(num(n)), "IP": fmt.Sprintf("10.0.%d.%d", i, v.id), "SECURITY_GROUPS": sgs})
			}
			size := num(body["primary_disk_size"])
			if size == 0 {
				size = 10
			}
			v.disks = []map[string]any{{"disk_id": 0, "image_id": 1, "size_gb": size}}
			f.vms[v.id], f.creates[opID] = v, v.id
		}
		if f.dropCreateResponses > 0 {
			f.dropCreateResponses--
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return nil
		}
		return map[string]any{"operation": "vm_create", "operation_id": opID, "execution_mode": "queue", "outcome": "accepted"}

	case "vm":
		v := f.vms[id(1)]
		if v == nil && f.done[id(1)] { // a destroyed VM still reads, in state DONE
			return map[string]any{"vm": map[string]any{"ID": seg[1], "NAME": "destroyed", "STATE": "6", "LCM_STATE": "0"}}
		}
		if v == nil {
			return map[string]any{"status": false, "vm": nil, "error_code": "access_check_failed", "error": []string{"could not check access"}}
		}
		if len(seg) == 2 {
			return map[string]any{"vm": v.row()}
		}
		switch seg[2] {
		case "operation-status":
			delete(f.busy, v.id)
			return map[string]any{"operation_status": "completed"}
		case "destroy":
			if body["name"] != v.name {
				return refuse("invalid_input", "Type the VM's name to confirm the deletion.")
			}
			if want, ok := body["expected_external_ref"]; ok && want != v.ref {
				return refuse("owner_mismatch", "the VM belongs to another owner")
			}
			if num(body["preserve_persistent"]) != 1 {
				for _, disk := range v.disks {
					imageID, ok := disk["image_id"].(int)
					if ok && f.vols[imageID]["persistent"] == true {
						delete(f.vols, imageID)
					}
				}
			}
			delete(f.vms, v.id)
			f.done[v.id] = true
			for _, fip := range f.fips {
				fip["attached_vms"] = slices.DeleteFunc(fip["attached_vms"].([]map[string]any), func(a map[string]any) bool { return a["vm_id"] == v.id })
			}
			return queued("vm_destroy")
		case "hostname":
			v.hostname = body["hostname"].(string)
			v.name = v.hostname // the real API renames the VM with its hostname
			return queued("hostname", v.id)
		case "resize":
			v.cpu, v.memMB = num(body["cpu"]), num(body["memory_gb"])*1024
			return queued("resize", v.id)
		case "tags":
			v.tags = strings.Split(body["tags"].(string), ",")
			return queued("vm_update_tags", v.id)
		case "disks":
			if len(seg) == 3 {
				return map[string]any{"boot_disk_id": 0, "disks": v.disks}
			}
			for i, d := range v.disks {
				if d["disk_id"] == id(3) && last == "resize" {
					d["size_gb"] = num(body["size_gb"])
				} else if d["disk_id"] == id(3) && last == "detach" {
					v.disks = slices.Delete(v.disks, i, i+1)
					break
				}
			}
			return queued("disk_"+last, v.id)
		case "backup-schedule":
			switch {
			case !post && !v.backupOn:
				return map[string]any{"schedule": map[string]any{"auto": 0, "limit": 100}}
			case !post:
				return map[string]any{"schedule": map[string]any{"auto": 1, "conf": v.backup}}
			case last == "enable":
				v.backupOn = true
				if v.backup == nil {
					v.backup = map[string]any{"daily": 1, "weekly": 1, "monthly": 1, "daily_number": 1, "weekly_number": 1, "monthly_number": 1, "daily_hour": 5, "weekly_hour": 21, "weekly_dow": 4}
				}
			case last == "disable":
				v.backupOn, v.backup = false, nil
			case !v.backupOn:
				return refuse("", "Automatic backups are not enabled for this VM.")
			default:
				hour := func(count, key string) any { // the real API forgets the hour of a tier that is off
					if num(body[count]) == 0 {
						return nil
					}
					return num(body[key])
				}
				v.backup = map[string]any{
					"daily": num(body["daily_enabled"]), "weekly": num(body["weekly_enabled"]), "monthly": num(body["monthly_enabled"]),
					"daily_number": num(body["daily_count"]), "weekly_number": num(body["weekly_count"]), "monthly_number": num(body["monthly_count"]),
					"daily_hour": hour("daily_count", "daily_hour"), "weekly_hour": hour("weekly_count", "weekly_hour"), "weekly_dow": num(body["weekly_dow"]),
				}
			}
			return queued("snapshot_schedule", v.id)
		case "security-groups":
			if !post {
				attach := []int{} // a list, as PHP sends it for NICs 0..n
				for range v.nics {
					attach = append(attach, 0)
				}
				versions := map[string]int{}
				for gid, g := range f.groups {
					versions[strconv.Itoa(gid)] = g.version
				}
				return map[string]any{"group_versions": versions, "attachment_versions": attach}
			}
			nic := v.nics[num(body["nic_id"])]
			sgs := strings.Split(nic["SECURITY_GROUPS"].(string), ",")
			want := strconv.Itoa(num(body["sg_id"]))
			sgs = slices.DeleteFunc(sgs, func(s string) bool { return s == want })
			if last == "attach" {
				sgs = append(sgs, want)
			}
			nic["SECURITY_GROUPS"] = strings.Join(sgs, ",")
			return queued("security_group_"+last, v.id)
		}

	case "private-networks":
		if !post {
			return map[string]any{"private_networks": values(f.nets, func(_ int, n map[string]any) any { return n })}
		}
		nid := f.id()
		dns, _ := body["dns"].(string)
		if dns == "" {
			dns = "8.8.8.8 1.1.1.1"
		}
		f.nets[nid] = map[string]any{"id": nid, "name": body["name"], "dns": dns, "method": "static", "address_ranges": []any{map[string]any{
			"ar_id": 0, "type": "IP4", "network_address": body["network_address"], "network_mask": body["network_mask"], "gateway": body["gateway"],
		}}}
		return map[string]any{"operation": "network_create", "execution_mode": "durable", "outcome": "succeeded", "network_id": nid}
	case "private-network":
		n := f.nets[id(1)]
		switch {
		case n == nil:
			return map[string]any{"status": false, "private_network": nil, "error": []string{"Private network not found or access denied."}}
		case len(seg) == 2:
			return map[string]any{"private_network": n}
		case last == "delete":
			for _, fip := range f.fips {
				if fip["network_id"] == id(1) {
					return refuse("policy_denied", "a floating IP still uses this network")
				}
			}
			delete(f.nets, id(1))
		default:
			n[last] = body[last]
		}
		return map[string]any{"operation": "network_" + last, "execution_mode": "durable", "outcome": "succeeded"}

	case "volumes":
		if !post {
			return map[string]any{"volumes": values(f.vols, func(_ int, v map[string]any) any { return v })}
		}
		vid := f.id()
		f.vols[vid] = map[string]any{"volume_id": vid, "name": body["name"], "managed": false, "persistent": true, "size_mb": num(body["size_gb"]) * 1024, "tags": []string{}}
		return map[string]any{"operation": "volume_create", "operation_id": "op-vol", "execution_mode": "queued", "outcome": "accepted"}
	case "volume":
		v := f.vols[id(1)]
		if v == nil {
			return map[string]any{"status": false, "volume": nil, "error": []string{"Volume not found or access denied."}}
		}
		switch last {
		case "rename":
			v["name"] = body["name"]
		case "tags":
			v["tags"] = body["tags"]
		case "delete":
			delete(f.vols, id(1))
			return map[string]any{"operation": "volume_delete", "operation_id": "op-vol", "execution_mode": "queued", "outcome": "accepted"}
		case "attach":
			vm := f.vms[num(body["vm_id"])]
			vm.disks = append(vm.disks, map[string]any{"disk_id": len(vm.disks) + 1, "image_id": id(1), "size_gb": num(v["size_mb"]) / 1024})
			return queued("volume_attach", vm.id)
		}
		return map[string]any{"operation": "volume_" + last, "operation_id": "x", "execution_mode": "direct", "outcome": "succeeded"}

	case "ssh-keys":
		name, _ := body["name"].(string)
		switch {
		case !post:
			return map[string]any{"ssh_keys": values(f.keys, func(n, k string) any { return map[string]any{"name": n, "public_key": k} })}
		case last == "delete" && f.keys[name] == "":
			return refuse("", "it is not in your saved keys")
		case last == "delete":
			delete(f.keys, name)
		default:
			f.keys[name] = body["public_key"].(string)
		}
		return map[string]any{"operation": "ssh_key", "execution_mode": "direct"}

	case "floating-ips":
		if len(seg) == 1 && !post {
			return map[string]any{"floating_ips": values(f.fips, func(_ int, v map[string]any) any { return v })}
		}
		if len(seg) == 1 {
			fid := f.id()
			f.fips[fid] = map[string]any{"floating_ip_id": fid, "label": body["label"], "state": "ready", "address": fmt.Sprintf("10.9.9.%d", fid),
				"network_id": num(body["network_id"]), "managed": false, "attached_vms": []map[string]any{}}
			return queued("floating_ip_allocate")
		}
		fip := f.fips[id(1)]
		if fip == nil {
			return map[string]any{"status": false, "floating_ip": nil, "error": []string{"Floating IP not found or access denied."}}
		}
		attached := fip["attached_vms"].([]map[string]any)
		switch last {
		case "update":
			fip["label"] = body["label"]
			return map[string]any{"operation": "floating_ip_update", "execution_mode": "direct"}
		case "delete":
			delete(f.fips, id(1))
		case "attach":
			fip["attached_vms"] = append(attached, map[string]any{"vm_id": num(body["vm_id"]), "nic_id": num(body["nic_id"])})
		case "detach":
			fip["attached_vms"] = slices.DeleteFunc(attached, func(a map[string]any) bool { return a["vm_id"] == num(body["vm_id"]) })
		default:
			return map[string]any{"floating_ip": fip}
		}
		if last == "delete" {
			return queued("floating_ip_release")
		}
		return queued("floating_ip_vm_"+last, num(body["vm_id"]))

	case "security-groups":
		if !post {
			return map[string]any{"collection_version": f.collVer, "security_groups": values(f.groups, func(gid int, g *fakeGroup) any {
				return map[string]any{"id": gid, "name": g.name}
			})}
		}
		if num(body["expected_collection_version"]) != f.collVer {
			return refuse("stale_generation", "the security group list changed")
		}
		f.collVer++
		f.groups[f.id()] = &fakeGroup{name: body["name"].(string), rules: f.fakeRules(body["rules"])}
		return map[string]any{"status": false, "outcome": "indeterminate", "execution_mode": "direct", "error": []string{"We could not confirm whether the change finished."}}
	case "security-group":
		g := f.groups[id(1)]
		if g == nil {
			return map[string]any{"status": false, "security_group": nil, "error": []string{"Security group not found or access denied."}}
		}
		if len(seg) == 2 {
			return map[string]any{"security_group": map[string]any{"id": id(1), "name": g.name, "rules": g.rules, "group_version": g.version, "rules_version": g.rulesV}}
		}
		if num(body["expected_group_version"]) != g.version {
			return refuse("stale_generation", "the security group changed")
		}
		g.version++
		switch last {
		case "rename":
			g.name = body["name"].(string)
		case "delete":
			delete(f.groups, id(1))
		case "update":
			g.rules, g.rulesV = f.fakeRules(body["rules"]), g.rulesV+1
			return map[string]any{"status": false, "outcome": "indeterminate", "execution_mode": "direct", "error": []string{"We could not confirm whether the change finished."}}
		}
		return map[string]any{"operation": "security_group_" + last, "execution_mode": "direct", "outcome": "succeeded"}
	}
	f.t.Errorf("fake API: unhandled %s %s", r.Method, r.URL.Path)
	return refuse("invalid_input", "unhandled route")
}

// fakeRules stores rules the way the real detail route returns them, with the
// source as OpenNebula's IP and SIZE (CIDR and single-address sources only).
func (f *fakeAPI) fakeRules(v any) []map[string]any {
	out := []map[string]any{}
	list, _ := v.([]any)
	for _, item := range list {
		rule := item.(map[string]any)
		icmp := ""
		if t, ok := rule["icmp_type"]; ok {
			icmp = strconv.Itoa(num(t))
		}
		port, _ := rule["port"].(string)
		out = append(out, map[string]any{"protocol": rule["protocol"], "rule_type": strings.ToUpper(rule["direction"].(string)), "network": "", "range": port, "icmp_type": icmp})
		if f.omitSources {
			continue
		}
		ip, size := "", ""
		if source, _ := rule["source"].(string); source != "" {
			p, err := netip.ParsePrefix(source)
			if err != nil {
				a := netip.MustParseAddr(source)
				p = netip.PrefixFrom(a, a.BitLen())
			}
			ip, size = p.Masked().Addr().String(), strconv.Itoa(1<<(p.Addr().BitLen()-p.Bits()))
		}
		out[len(out)-1]["ip"], out[len(out)-1]["size"] = ip, size
	}
	return out
}
