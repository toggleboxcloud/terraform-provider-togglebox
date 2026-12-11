package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

type volumeResource struct{ base }

var _ resource.ResourceWithImportState = &volumeResource{}

type volumeModel struct {
	ID        types.Int64  `tfsdk:"id"`
	ServiceID types.Int64  `tfsdk:"service_id"`
	Name      types.String `tfsdk:"name"`
	SizeGB    types.Int64  `tfsdk:"size_gb"`
	Tags      types.Set    `tfsdk:"tags"`
}

func (r *volumeResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume"
}

func (r *volumeResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A persistent data volume. Its data outlives any VM it is attached to and is deleted with the volume.",
		Attributes: map[string]schema.Attribute{
			"id":         idAttribute("Volume"),
			"service_id": serviceIDAttribute(),
			"name":       schema.StringAttribute{Required: true, Validators: []validator.String{noOuterWhitespace}, MarkdownDescription: "Name, 1 to 128 characters. Renamed in place."},
			"size_gb": schema.Int64Attribute{
				Required: true, Validators: []validator.Int64{int64validator.AtLeast(1)},
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.RequiresReplace()},
				MarkdownDescription: "Size in GB. The API cannot resize a volume, so changing it replaces the volume and loses its data.",
			},
			"tags": schema.SetAttribute{
				ElementType: types.StringType, Optional: true, Computed: true,
				PlanModifiers:       []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "Up to 10 tags of letters, numbers, spaces, `_` and `-`.",
			},
		},
	}
}

func (r *volumeResource) read(ctx context.Context, m *volumeModel, diags *diag.Diagnostics) error {
	v, err := r.client.GetVolume(ctx, int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64()))
	if err != nil {
		return err
	}
	m.Name, m.SizeGB = types.StringValue(v.Name), types.Int64Value(int64(v.SizeMB)/1024)
	m.Tags = stringSet(ctx, v.Tags, diags)
	return nil
}

func (r *volumeResource) setTags(ctx context.Context, m *volumeModel) error {
	var tags []string
	m.Tags.ElementsAs(ctx, &tags, false)
	return r.client.SetVolumeTags(ctx, int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64()), tags)
}

func (r *volumeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m volumeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	defer r.lockService(service)()
	v, err := r.client.CreateVolume(ctx, service, m.Name.ValueString(), int(m.SizeGB.ValueInt64()), pollInterval)
	if err != nil {
		apiError(&resp.Diagnostics, "create volume "+m.Name.ValueString(), err)
		return
	}
	m.ID, m.ServiceID = types.Int64Value(int64(v.ID)), types.Int64Value(int64(service))
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), m.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), m.ServiceID)...)
	if !m.Tags.IsUnknown() && !m.Tags.IsNull() {
		if err := r.setTags(ctx, &m); err != nil {
			apiError(&resp.Diagnostics, "set the volume's tags", err)
			return
		}
	}
	if err := r.read(ctx, &m, &resp.Diagnostics); err != nil {
		apiError(&resp.Diagnostics, "read the new volume", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *volumeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m volumeModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.read(ctx, &m, &resp.Diagnostics); errors.Is(err, tbx.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	} else if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("read volume %d", m.ID.ValueInt64()), err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *volumeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state volumeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID, plan.ServiceID = state.ID, state.ServiceID
	if !plan.Name.Equal(state.Name) {
		if err := r.client.RenameVolume(ctx, int(state.ServiceID.ValueInt64()), int(state.ID.ValueInt64()), plan.Name.ValueString()); err != nil {
			apiError(&resp.Diagnostics, "rename the volume", err)
			return
		}
	}
	if !plan.Tags.IsUnknown() && !plan.Tags.Equal(state.Tags) {
		if err := r.setTags(ctx, &plan); err != nil {
			apiError(&resp.Diagnostics, "set the volume's tags", err)
			return
		}
	}
	if err := r.read(ctx, &plan, &resp.Diagnostics); err != nil {
		apiError(&resp.Diagnostics, "read the volume after the update", err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *volumeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m volumeModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	service, id := int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64())
	if _, err := r.client.GetVolume(ctx, service, id); errors.Is(err, tbx.ErrNotFound) {
		return
	}
	err := r.settle(ctx, service, func() (tbx.Operation, error) { return r.client.DeleteVolume(ctx, service, id) })
	if err == nil {
		err = waitFor(ctx, "the volume to disappear", func() (bool, error) {
			_, err := r.client.GetVolume(ctx, service, id)
			return errors.Is(err, tbx.ErrNotFound), nil
		})
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("delete volume %d", id), err)
	}
}

func (r *volumeResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	ids := importIDs(req.ID, 2, "<service_id>/<volume_id>", &resp.Diagnostics)
	if ids == nil {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), ids[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), ids[1])...)
}
