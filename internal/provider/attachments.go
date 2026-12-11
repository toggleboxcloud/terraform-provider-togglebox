package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

// Every attachment attribute replaces the attachment, so none has an Update.
var replaceInt = []planmodifier.Int64{int64planmodifier.RequiresReplace()}

func requiredID(desc string) schema.Int64Attribute {
	return schema.Int64Attribute{Required: true, PlanModifiers: replaceInt, MarkdownDescription: desc + " Changing it replaces the attachment."}
}

// importAttachment sets service_id plus the named attributes from "<service>/<a>/<b>...".
func importAttachment(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse, names ...string) {
	ids := importIDs(req.ID, len(names)+1, "<service_id>/<"+strings.Join(names, ">/<")+">", &resp.Diagnostics)
	if ids == nil {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), ids[0])...)
	for i, name := range names {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(name), ids[i+1])...)
	}
}

// --- volume attachment ---

type volumeAttachmentResource struct{ base }

var _ resource.ResourceWithImportState = &volumeAttachmentResource{}

type volumeAttachmentModel struct {
	ServiceID types.Int64 `tfsdk:"service_id"`
	VolumeID  types.Int64 `tfsdk:"volume_id"`
	VMID      types.Int64 `tfsdk:"vm_id"`
	DiskID    types.Int64 `tfsdk:"disk_id"`
}

func (r *volumeAttachmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume_attachment"
}

func (r *volumeAttachmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Attaches a volume to a VM as an extra disk. Destroying the attachment detaches the disk and keeps the volume. " +
			"Only persistent volumes are accepted, because detaching a non-persistent disk destroys its data.",
		Attributes: map[string]schema.Attribute{
			"service_id": serviceIDAttribute(),
			"volume_id":  requiredID("Volume to attach."),
			"vm_id":      requiredID("VM to attach it to."),
			"disk_id": schema.Int64Attribute{
				Computed:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
				MarkdownDescription: "The disk's ID on the VM.",
			},
		},
	}
}

// diskOf returns the VM disk backed by the volume, or -1.
func (r *volumeAttachmentResource) diskOf(ctx context.Context, service, vmID, volumeID int) (int, error) {
	disks, _, err := r.client.ListDisks(ctx, service, vmID)
	for _, d := range disks {
		if int(d.ImageID) == volumeID {
			return int(d.ID), err
		}
	}
	return -1, err
}

func (r *volumeAttachmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m volumeAttachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	volumeID, vmID := int(m.VolumeID.ValueInt64()), int(m.VMID.ValueInt64())
	defer r.lockVM(vmID)()
	vol, err := r.client.GetVolume(ctx, service, volumeID)
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("read volume %d", volumeID), err)
		return
	}
	if !vol.Persistent {
		resp.Diagnostics.AddError("Volume is not persistent",
			fmt.Sprintf("Volume %d is not persistent: detaching it later would destroy its data, so this provider does not attach it.", volumeID))
		return
	}
	// Already attached means an earlier create attached it and then failed.
	disk, err := r.diskOf(ctx, service, vmID, volumeID)
	if err == nil && disk < 0 {
		err = r.settle(ctx, service, func() (tbx.Operation, error) { return r.client.AttachVolume(ctx, service, volumeID, vmID) })
	}
	if err == nil {
		err = waitFor(ctx, "the disk to appear on the VM", func() (bool, error) {
			disk, err = r.diskOf(ctx, service, vmID, volumeID)
			return disk >= 0, err
		})
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("attach volume %d to VM %d", volumeID, vmID), err)
		return
	}
	m.ServiceID, m.DiskID = types.Int64Value(int64(service)), types.Int64Value(int64(disk))
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *volumeAttachmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m volumeAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	service, vmID := int(m.ServiceID.ValueInt64()), int(m.VMID.ValueInt64())
	disk, err := r.diskOf(ctx, service, vmID, int(m.VolumeID.ValueInt64()))
	if err != nil {
		if _, gerr := r.client.GetVM(ctx, service, vmID); errors.Is(gerr, tbx.ErrNotFound) {
			resp.State.RemoveResource(ctx)
			return
		}
		apiError(&resp.Diagnostics, fmt.Sprintf("read the disks of VM %d", vmID), err)
		return
	}
	if disk < 0 {
		resp.State.RemoveResource(ctx)
		return
	}
	m.DiskID = types.Int64Value(int64(disk))
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *volumeAttachmentResource) Update(context.Context, resource.UpdateRequest, *resource.UpdateResponse) {
}

func (r *volumeAttachmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m volumeAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	service, vmID, volumeID := int(m.ServiceID.ValueInt64()), int(m.VMID.ValueInt64()), int(m.VolumeID.ValueInt64())
	defer r.lockVM(vmID)()
	if _, err := r.client.GetVM(ctx, service, vmID); errors.Is(err, tbx.ErrNotFound) {
		return
	}
	disk, err := r.diskOf(ctx, service, vmID, volumeID)
	if err == nil && disk < 0 {
		return
	}
	if err == nil {
		var vol tbx.Volume
		vol, err = r.client.GetVolume(ctx, service, volumeID)
		if errors.Is(err, tbx.ErrNotFound) {
			return
		}
		if err == nil && !vol.Persistent {
			resp.Diagnostics.AddError("Volume is not persistent", fmt.Sprintf("Detaching volume %d would destroy its data.", volumeID))
			return
		}
	}
	if err == nil {
		err = r.settle(ctx, service, func() (tbx.Operation, error) { return r.client.DetachDisk(ctx, service, vmID, disk) })
	}
	if err == nil {
		err = waitFor(ctx, "the disk to detach", func() (bool, error) {
			disk, err := r.diskOf(ctx, service, vmID, volumeID)
			return disk < 0, err
		})
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("detach volume %d from VM %d", volumeID, vmID), err)
	}
}

func (r *volumeAttachmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importAttachment(ctx, req, resp, "vm_id", "volume_id")
}

// --- floating IP attachment ---

type floatingIPAttachmentResource struct{ base }

var _ resource.ResourceWithImportState = &floatingIPAttachmentResource{}

type floatingIPAttachmentModel struct {
	ServiceID    types.Int64 `tfsdk:"service_id"`
	FloatingIPID types.Int64 `tfsdk:"floating_ip_id"`
	VMID         types.Int64 `tfsdk:"vm_id"`
	NICID        types.Int64 `tfsdk:"nic_id"`
}

func (r *floatingIPAttachmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_floating_ip_attachment"
}

func (r *floatingIPAttachmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Attaches a floating IP to one interface of a VM. The interface must be on the floating IP's network.",
		Attributes: map[string]schema.Attribute{
			"service_id":     serviceIDAttribute(),
			"floating_ip_id": requiredID("Floating IP to attach."),
			"vm_id":          requiredID("VM to attach it to."),
			"nic_id":         requiredID("Interface on that VM, from the VM's `nics`."),
		},
	}
}

// attachedNIC returns the NIC the floating IP holds on the VM, or -1.
func (r *floatingIPAttachmentResource) attachedNIC(ctx context.Context, service, fipID, vmID int) (int, error) {
	f, err := r.client.GetFloatingIP(ctx, service, fipID)
	for _, a := range f.Attached {
		if int(a.VMID) == vmID {
			return int(a.NICID), err
		}
	}
	return -1, err
}

func (r *floatingIPAttachmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m floatingIPAttachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	fipID, vmID, nicID := int(m.FloatingIPID.ValueInt64()), int(m.VMID.ValueInt64()), int(m.NICID.ValueInt64())
	defer r.lockVM(vmID)()
	// Already attached means an earlier create attached it and then failed.
	nic, err := r.attachedNIC(ctx, service, fipID, vmID)
	if err == nil && nic != nicID {
		err = r.settle(ctx, service, func() (tbx.Operation, error) { return r.client.AttachFloatingIP(ctx, service, fipID, vmID, nicID) })
	}
	if err == nil {
		err = waitFor(ctx, "the floating IP to attach", func() (bool, error) {
			nic, err := r.attachedNIC(ctx, service, fipID, vmID)
			return nic >= 0, err
		})
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("attach floating IP %d to VM %d", fipID, vmID), err)
		return
	}
	m.ServiceID = types.Int64Value(int64(service))
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *floatingIPAttachmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m floatingIPAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	nic, err := r.attachedNIC(ctx, int(m.ServiceID.ValueInt64()), int(m.FloatingIPID.ValueInt64()), int(m.VMID.ValueInt64()))
	if errors.Is(err, tbx.ErrNotFound) || (err == nil && nic < 0) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("read floating IP %d", m.FloatingIPID.ValueInt64()), err)
		return
	}
	m.NICID = types.Int64Value(int64(nic))
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *floatingIPAttachmentResource) Update(context.Context, resource.UpdateRequest, *resource.UpdateResponse) {
}

func (r *floatingIPAttachmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m floatingIPAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	service, fipID, vmID := int(m.ServiceID.ValueInt64()), int(m.FloatingIPID.ValueInt64()), int(m.VMID.ValueInt64())
	defer r.lockVM(vmID)()
	nic, err := r.attachedNIC(ctx, service, fipID, vmID)
	if errors.Is(err, tbx.ErrNotFound) || (err == nil && nic < 0) {
		return
	}
	if err == nil {
		err = r.settle(ctx, service, func() (tbx.Operation, error) { return r.client.DetachFloatingIP(ctx, service, fipID, vmID) })
	}
	if err == nil {
		err = waitFor(ctx, "the floating IP to detach", func() (bool, error) {
			nic, err := r.attachedNIC(ctx, service, fipID, vmID)
			if errors.Is(err, tbx.ErrNotFound) {
				return true, nil
			}
			return err == nil && nic < 0, err
		})
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("detach floating IP %d from VM %d", fipID, vmID), err)
	}
}

func (r *floatingIPAttachmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importAttachment(ctx, req, resp, "floating_ip_id", "vm_id")
}

// --- security group attachment ---

type securityGroupAttachmentResource struct{ base }

var _ resource.ResourceWithImportState = &securityGroupAttachmentResource{}

type securityGroupAttachmentModel struct {
	ServiceID       types.Int64 `tfsdk:"service_id"`
	SecurityGroupID types.Int64 `tfsdk:"security_group_id"`
	VMID            types.Int64 `tfsdk:"vm_id"`
	NICID           types.Int64 `tfsdk:"nic_id"`
}

func (r *securityGroupAttachmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_security_group_attachment"
}

func (r *securityGroupAttachmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Attaches a security group to one interface of a VM.",
		Attributes: map[string]schema.Attribute{
			"service_id":        serviceIDAttribute(),
			"security_group_id": requiredID("Security group to attach."),
			"vm_id":             requiredID("VM that owns the interface."),
			"nic_id":            requiredID("Interface on that VM, from the VM's `nics`."),
		},
	}
}

// attached reports whether the NIC carries the group.
func (r *securityGroupAttachmentResource) attached(ctx context.Context, m securityGroupAttachmentModel, service int) (bool, error) {
	vm, err := r.client.GetVM(ctx, service, int(m.VMID.ValueInt64()))
	for _, nic := range vm.Template.NICs {
		if int64(nic.ID) == m.NICID.ValueInt64() {
			return slices.Contains(strings.Split(nic.SecurityGroups, ","), strconv.FormatInt(m.SecurityGroupID.ValueInt64(), 10)), err
		}
	}
	return false, err
}

func (r *securityGroupAttachmentResource) set(ctx context.Context, m securityGroupAttachmentModel, service int, attach bool) error {
	vmID := int(m.VMID.ValueInt64())
	defer r.lockVM(vmID)()
	err := r.settle(ctx, service, func() (tbx.Operation, error) {
		return r.client.SetVMSecurityGroup(ctx, service, vmID, int(m.NICID.ValueInt64()), int(m.SecurityGroupID.ValueInt64()), attach)
	})
	if err != nil {
		return err
	}
	return waitFor(ctx, "the security group change to show on the interface", func() (bool, error) {
		on, err := r.attached(ctx, m, service)
		return on == attach, err
	})
}

func (r *securityGroupAttachmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m securityGroupAttachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	if err := r.set(ctx, m, service, true); err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("attach security group %d to VM %d", m.SecurityGroupID.ValueInt64(), m.VMID.ValueInt64()), err)
		return
	}
	m.ServiceID = types.Int64Value(int64(service))
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *securityGroupAttachmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m securityGroupAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	on, err := r.attached(ctx, m, int(m.ServiceID.ValueInt64()))
	if errors.Is(err, tbx.ErrNotFound) || (err == nil && !on) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("read VM %d", m.VMID.ValueInt64()), err)
	}
}

func (r *securityGroupAttachmentResource) Update(context.Context, resource.UpdateRequest, *resource.UpdateResponse) {
}

func (r *securityGroupAttachmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m securityGroupAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	service := int(m.ServiceID.ValueInt64())
	on, err := r.attached(ctx, m, service)
	if errors.Is(err, tbx.ErrNotFound) || (err == nil && !on) {
		return
	}
	if err == nil {
		err = r.set(ctx, m, service, false)
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("detach security group %d from VM %d", m.SecurityGroupID.ValueInt64(), m.VMID.ValueInt64()), err)
	}
}

func (r *securityGroupAttachmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importAttachment(ctx, req, resp, "vm_id", "nic_id", "security_group_id")
}
