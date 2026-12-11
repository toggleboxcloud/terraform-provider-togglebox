package provider

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

type sshKeyResource struct{ base }

var _ resource.ResourceWithImportState = &sshKeyResource{}

type sshKeyModel struct {
	ServiceID types.Int64  `tfsdk:"service_id"`
	Name      types.String `tfsdk:"name"`
	PublicKey types.String `tfsdk:"public_key"`
}

func (r *sshKeyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ssh_key"
}

func (r *sshKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "A saved SSH public key. Saved keys belong to the account, not to one service; the name identifies the key.",
		Attributes: map[string]schema.Attribute{
			"service_id": serviceIDAttribute(),
			"name":       schema.StringAttribute{Required: true, PlanModifiers: replace, MarkdownDescription: "Key name: a letter, then letters, digits, `_`, `.` or `-`. Changing it replaces the key."},
			"public_key": schema.StringAttribute{Required: true, PlanModifiers: replace, MarkdownDescription: "Public key in OpenSSH format, without a trailing newline. Changing it replaces the key."},
		},
	}
}

func (r *sshKeyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m sshKeyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.AddSSHKey(ctx, service, tbx.SSHKey{Name: m.Name.ValueString(), PublicKey: m.PublicKey.ValueString()}); err != nil {
		apiError(&resp.Diagnostics, "save SSH key "+m.Name.ValueString(), err)
		return
	}
	m.ServiceID = types.Int64Value(int64(service))
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *sshKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m sshKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key, err := r.client.GetSSHKey(ctx, int(m.ServiceID.ValueInt64()), m.Name.ValueString())
	if errors.Is(err, tbx.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "read SSH key "+m.Name.ValueString(), err)
		return
	}
	m.PublicKey = types.StringValue(key.PublicKey)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// Update is never called: every attribute replaces the key.
func (r *sshKeyResource) Update(context.Context, resource.UpdateRequest, *resource.UpdateResponse) {}

func (r *sshKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m sshKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	service, name := int(m.ServiceID.ValueInt64()), m.Name.ValueString()
	if err := r.client.DeleteSSHKey(ctx, service, name); err != nil {
		if _, gerr := r.client.GetSSHKey(ctx, service, name); errors.Is(gerr, tbx.ErrNotFound) {
			return // already gone
		}
		apiError(&resp.Diagnostics, "delete SSH key "+name, err)
	}
}

func (r *sshKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	svc, name, ok := strings.Cut(req.ID, "/")
	id, err := strconv.ParseInt(svc, 10, 64)
	if !ok || err != nil || name == "" {
		resp.Diagnostics.AddError("Invalid import ID", "Expected <service_id>/<key name>, got "+strconv.Quote(req.ID)+".")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), name)...)
}
