package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

type networkResource struct{ base }

var _ resource.ResourceWithImportState = &networkResource{}

type networkModel struct {
	ID             types.Int64  `tfsdk:"id"`
	ServiceID      types.Int64  `tfsdk:"service_id"`
	TemplateID     types.Int64  `tfsdk:"template_id"`
	Name           types.String `tfsdk:"name"`
	NetworkAddress types.String `tfsdk:"network_address"`
	NetworkMask    types.String `tfsdk:"network_mask"`
	Gateway        types.String `tfsdk:"gateway"`
	DNS            types.String `tfsdk:"dns"`
	Method         types.String `tfsdk:"method"`
}

func (r *networkResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_private_network"
}

func (r *networkResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "A private network. A service creates one network at a time, and a network cannot be " +
			"deleted while an interface or a floating IP still uses it.\n\n" +
			"The API does not return `template_id`. After an import it is empty, and the next apply records the configured value without touching the network.",
		Attributes: map[string]schema.Attribute{
			"id":         idAttribute("Network"),
			"service_id": serviceIDAttribute(),
			"template_id": schema.Int64Attribute{
				Required:            true,
				PlanModifiers:       []planmodifier.Int64{replaceUnlessImportedInt64()},
				MarkdownDescription: "Network template that fixes the location. No API route lists these: take the ID from the client area's private network form. Changing it replaces the network.",
			},
			"name":            schema.StringAttribute{Required: true, PlanModifiers: replace, MarkdownDescription: "Name, 1 to 128 characters. The API has no rename, so changing it replaces the network."},
			"network_address": schema.StringAttribute{Required: true, PlanModifiers: replace, MarkdownDescription: "IPv4 network address, for example `10.20.0.0`. Changing it replaces the network."},
			"network_mask":    schema.StringAttribute{Required: true, PlanModifiers: replace, MarkdownDescription: "IPv4 netmask, for example `255.255.255.0`. Changing it replaces the network."},
			"gateway":         schema.StringAttribute{Required: true, PlanModifiers: replace, MarkdownDescription: "IPv4 gateway inside the network. Changing it replaces the network."},
			"dns": schema.StringAttribute{
				Optional: true, Computed: true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "DNS servers, space-separated. Changed in place.",
			},
			"method": schema.StringAttribute{
				Optional: true, Computed: true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "How guests configure the interface: `static`, `dhcp` or `skip`. Changed in place.",
			},
		},
	}
}

func (r *networkResource) read(ctx context.Context, m *networkModel) error {
	n, err := r.client.GetNetwork(ctx, int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64()))
	if err != nil {
		return err
	}
	m.Name, m.DNS, m.Method = types.StringValue(n.Name), types.StringValue(n.DNS), types.StringValue(n.Method)
	if len(n.AddressRanges) > 0 {
		ar := n.AddressRanges[0]
		m.NetworkAddress, m.NetworkMask, m.Gateway = types.StringValue(ar.NetworkAddress), types.StringValue(ar.NetworkMask), types.StringValue(ar.Gateway)
	}
	return nil
}

func (r *networkResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m networkModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	defer r.lockService(service)()
	id, err := r.client.CreateNetwork(ctx, service, tbx.CreateNetworkRequest{
		TemplateID: int(m.TemplateID.ValueInt64()), Name: m.Name.ValueString(),
		NetworkAddress: m.NetworkAddress.ValueString(), NetworkMask: m.NetworkMask.ValueString(), Gateway: m.Gateway.ValueString(),
		DNS: m.DNS.ValueString(), Method: m.Method.ValueString(),
	})
	if err != nil {
		apiError(&resp.Diagnostics, "create private network "+m.Name.ValueString(), err)
		return
	}
	m.ID, m.ServiceID = types.Int64Value(int64(id)), types.Int64Value(int64(service))
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), m.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), m.ServiceID)...)
	// The network can take a moment to be readable after the create returns.
	err = waitFor(ctx, "the network to be readable", func() (bool, error) {
		err := r.read(ctx, &m)
		if errors.Is(err, tbx.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	})
	if err != nil {
		apiError(&resp.Diagnostics, "read the new private network", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *networkResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m networkModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.read(ctx, &m); errors.Is(err, tbx.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	} else if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("read private network %d", m.ID.ValueInt64()), err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *networkResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state networkModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	service, id := int(state.ServiceID.ValueInt64()), int(state.ID.ValueInt64())
	if !plan.DNS.IsUnknown() && !plan.DNS.Equal(state.DNS) {
		if err := r.client.SetNetworkDNS(ctx, service, id, plan.DNS.ValueString()); err != nil {
			apiError(&resp.Diagnostics, "set the network's DNS servers", err)
			return
		}
	}
	if !plan.Method.IsUnknown() && !plan.Method.Equal(state.Method) {
		if err := r.client.SetNetworkMethod(ctx, service, id, plan.Method.ValueString()); err != nil {
			apiError(&resp.Diagnostics, "set the network's addressing method", err)
			return
		}
	}
	if err := r.read(ctx, &plan); err != nil {
		apiError(&resp.Diagnostics, "read the private network after the update", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *networkResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m networkModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	service, id := int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64())
	// A just-destroyed VM or floating IP can hold its lease for a few seconds, so retry refusals.
	var last error
	err := waitFor(ctx, "the network to be deleted", func() (bool, error) {
		if _, err := r.client.GetNetwork(ctx, service, id); errors.Is(err, tbx.ErrNotFound) {
			return true, nil
		}
		last = r.client.DeleteNetwork(ctx, service, id)
		return false, nil
	})
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("delete private network %d", id), errors.Join(err, last))
	}
}

func (r *networkResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	ids := importIDs(req.ID, 2, "<service_id>/<network_id>", &resp.Diagnostics)
	if ids == nil {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), ids[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), ids[1])...)
}
