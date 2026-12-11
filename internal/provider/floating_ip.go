package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

type floatingIPResource struct{ base }

var _ resource.ResourceWithImportState = &floatingIPResource{}

type floatingIPModel struct {
	ID        types.Int64  `tfsdk:"id"`
	ServiceID types.Int64  `tfsdk:"service_id"`
	Label     types.String `tfsdk:"label"`
	NetworkID types.Int64  `tfsdk:"network_id"`
	Address   types.String `tfsdk:"address"`
}

func (r *floatingIPResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_floating_ip"
}

func (r *floatingIPResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A floating IP: an address on one network that can move between VMs with an interface on that network.",
		Attributes: map[string]schema.Attribute{
			"id":         idAttribute("Floating IP"),
			"service_id": serviceIDAttribute(),
			"label":      schema.StringAttribute{Required: true, Validators: []validator.String{noOuterWhitespace}, MarkdownDescription: "Display name. Changed in place."},
			"network_id": schema.Int64Attribute{
				Required:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.RequiresReplace()},
				MarkdownDescription: "Network the address comes from. Changing it replaces the floating IP.",
			},
			"address": schema.StringAttribute{
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "The allocated address.",
			},
		},
	}
}

func (m *floatingIPModel) set(f tbx.FloatingIP) {
	m.ID, m.Label = types.Int64Value(int64(f.ID)), types.StringValue(f.Label)
	m.NetworkID, m.Address = types.Int64Value(int64(f.NetworkID)), types.StringValue(f.Address)
}

func (r *floatingIPResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m floatingIPModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	defer r.lockService(service)()
	f, err := r.client.AllocateFloatingIP(ctx, service, int(m.NetworkID.ValueInt64()), m.Label.ValueString(), pollInterval)
	if err != nil {
		apiError(&resp.Diagnostics, "allocate floating IP "+m.Label.ValueString(), err)
		return
	}
	m.set(f)
	m.ServiceID = types.Int64Value(int64(service))
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *floatingIPResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m floatingIPModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	f, err := r.client.GetFloatingIP(ctx, int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64()))
	if errors.Is(err, tbx.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("read floating IP %d", m.ID.ValueInt64()), err)
		return
	}
	m.set(f)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *floatingIPResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state floatingIPModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.SetFloatingIPLabel(ctx, int(state.ServiceID.ValueInt64()), int(state.ID.ValueInt64()), plan.Label.ValueString()); err != nil {
		apiError(&resp.Diagnostics, "rename the floating IP", err)
		return
	}
	state.Label = plan.Label
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *floatingIPResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m floatingIPModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	service, id := int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64())
	if _, err := r.client.GetFloatingIP(ctx, service, id); errors.Is(err, tbx.ErrNotFound) {
		return
	}
	err := r.settle(ctx, service, func() (tbx.Operation, error) { return r.client.ReleaseFloatingIP(ctx, service, id) })
	if err == nil {
		err = waitFor(ctx, "the floating IP to be released", func() (bool, error) {
			_, err := r.client.GetFloatingIP(ctx, service, id)
			return errors.Is(err, tbx.ErrNotFound), nil
		})
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("release floating IP %d", id), err)
	}
}

func (r *floatingIPResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	ids := importIDs(req.ID, 2, "<service_id>/<floating_ip_id>", &resp.Diagnostics)
	if ids == nil {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), ids[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), ids[1])...)
}
