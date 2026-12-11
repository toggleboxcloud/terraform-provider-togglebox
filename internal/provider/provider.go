// Package provider implements the ToggleBox provider on the User API.
package provider

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

type toggleboxProvider struct{ version string }

// New returns the provider factory.
func New(version string) func() provider.Provider {
	return func() provider.Provider { return &toggleboxProvider{version: version} }
}

func (p *toggleboxProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "togglebox"
	resp.Version = p.version
}

func (p *toggleboxProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages ToggleBox Cloud VPS resources through the ToggleBox User API with a personal access token.",
		Attributes: map[string]schema.Attribute{
			"token": schema.StringAttribute{
				Optional: true, Sensitive: true,
				MarkdownDescription: "Personal access token (`tbpat_...`), created at <https://manage.togglebox.com/userapi&action=tokens>. Defaults to the `TOGGLEBOX_API_TOKEN` environment variable.",
			},
			"url": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "API origin. Defaults to `TOGGLEBOX_URL`, then `" + tbx.DefaultBaseURL + "`.",
			},
			"service_id": schema.Int64Attribute{
				Optional:            true,
				MarkdownDescription: "Default Cloud service ID for resources that do not set their own. Defaults to `TOGGLEBOX_SERVICE_ID`.",
			},
		},
	}
}

// providerData is what every resource and data source gets.
type providerData struct {
	client       *tbx.Client
	serviceID    int64    // 0 when no default is configured
	vmLocks      sync.Map // VM ID -> *sync.Mutex
	serviceLocks sync.Map // service ID -> *sync.Mutex
}

// lockVM serialises this provider's actions on one VM. The API refuses an
// action while another is running on the same VM, and Terraform applies a VM's
// attachments in parallel. It returns the unlock.
func (p *providerData) lockVM(vmID int) func() {
	mu, _ := p.vmLocks.LoadOrStore(vmID, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// lockService serialises service-scoped creates that share a collection version
// or discover new objects by diffing the list.
func (p *providerData) lockService(service int) func() {
	mu, _ := p.serviceLocks.LoadOrStore(service, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

func (p *toggleboxProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg struct {
		Token     types.String `tfsdk:"token"`
		URL       types.String `tfsdk:"url"`
		ServiceID types.Int64  `tfsdk:"service_id"`
	}
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	token := cfg.Token.ValueString()
	if token == "" {
		token = os.Getenv("TOGGLEBOX_API_TOKEN")
	}
	if token == "" {
		resp.Diagnostics.AddAttributeError(path.Root("token"), "Missing API token",
			"Set the provider's token attribute or the TOGGLEBOX_API_TOKEN environment variable.")
		return
	}
	url := cfg.URL.ValueString()
	if url == "" {
		url = os.Getenv("TOGGLEBOX_URL")
	}
	data := &providerData{serviceID: cfg.ServiceID.ValueInt64(), client: &tbx.Client{BaseURL: url, Token: token, HTTP: &http.Client{
		Transport: retryTransport{next: http.DefaultTransport},
		// Never follow a redirect: it would carry the token to another origin.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}}
	if data.serviceID == 0 {
		if env := os.Getenv("TOGGLEBOX_SERVICE_ID"); env != "" {
			n, err := strconv.ParseInt(env, 10, 64)
			if err != nil {
				resp.Diagnostics.AddError("Invalid TOGGLEBOX_SERVICE_ID", "It must be a number, got "+strconv.Quote(env)+".")
				return
			}
			data.serviceID = n
		}
	}
	resp.ResourceData = data
	resp.DataSourceData = data
}

func (p *toggleboxProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		func() resource.Resource { return &vmResource{} },
		func() resource.Resource { return &networkResource{} },
		func() resource.Resource { return &volumeResource{} },
		func() resource.Resource { return &volumeAttachmentResource{} },
		func() resource.Resource { return &sshKeyResource{} },
		func() resource.Resource { return &floatingIPResource{} },
		func() resource.Resource { return &floatingIPAttachmentResource{} },
		func() resource.Resource { return &securityGroupResource{} },
		func() resource.Resource { return &securityGroupAttachmentResource{} },
		func() resource.Resource { return &backupScheduleResource{} },
	}
}

func (p *toggleboxProvider) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		func() datasource.DataSource { return &templatesDataSource{} },
		func() datasource.DataSource { return &networksDataSource{} },
		func() datasource.DataSource { return &securityGroupsDataSource{} },
	}
}
