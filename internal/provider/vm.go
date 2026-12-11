package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

type vmResource struct{ base }

var (
	_ resource.ResourceWithImportState = &vmResource{}
	_ resource.ResourceWithModifyPlan  = &vmResource{}
)

type vmModel struct {
	ID              types.Int64    `tfsdk:"id"`
	ServiceID       types.Int64    `tfsdk:"service_id"`
	Hostname        types.String   `tfsdk:"hostname"`
	TemplateID      types.Int64    `tfsdk:"template_id"`
	CPU             types.Int64    `tfsdk:"cpu"`
	Memory          types.Int64    `tfsdk:"memory"`
	DiskSize        types.Int64    `tfsdk:"disk_size"`
	NetworkIDs      types.List     `tfsdk:"network_ids"`
	SSHPublicKey    types.String   `tfsdk:"ssh_public_key"`
	SecurityGroupID types.Int64    `tfsdk:"security_group_id"`
	BootContext     types.Map      `tfsdk:"boot_context"`
	Tags            types.Set      `tfsdk:"tags"`
	ExternalRef     types.String   `tfsdk:"external_ref"`
	Name            types.String   `tfsdk:"name"`
	IPs             types.List     `tfsdk:"ips"`
	NICs            types.List     `tfsdk:"nics"`
	Timeouts        timeouts.Value `tfsdk:"timeouts"`
}

var nicType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"id": types.Int64Type, "network_id": types.Int64Type, "ip": types.StringType,
}}

func (r *vmResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vm"
}

func (r *vmResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replaceInt := []planmodifier.Int64{int64planmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "A Cloud VPS virtual machine.\n\n" +
			"Destroying it deletes the VM and its non-persistent disks. The API never returns `ssh_public_key`, " +
			"`boot_context` or `security_group_id`, so they are not checked for drift. After an import they are empty, " +
			"and the next apply records the configured values without touching the VM.",
		Attributes: map[string]schema.Attribute{
			"id":         idAttribute("VM"),
			"service_id": serviceIDAttribute(),
			"hostname": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Hostname, unique within the service. Changed in place.",
			},
			"template_id": schema.Int64Attribute{
				Required: true, PlanModifiers: replaceInt,
				MarkdownDescription: "Template to install, from `togglebox_templates`. Changing it replaces the VM. A template looked up by name gets a new ID with each build, so add `lifecycle { ignore_changes = [template_id] }` unless you want that build installed on a fresh VM.",
			},
			"cpu": schema.Int64Attribute{
				Required: true, Validators: []validator.Int64{int64validator.AtLeast(1)},
				MarkdownDescription: "Number of CPUs. Resized in place.",
			},
			"memory": schema.Int64Attribute{
				Required: true, Validators: []validator.Int64{int64validator.AtLeast(1)},
				MarkdownDescription: "Memory in whole GB. Resized in place. VMs with fractional GB of memory cannot be managed.",
			},
			"disk_size": schema.Int64Attribute{
				Optional: true, Computed: true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
				MarkdownDescription: "Boot disk size in GB. Defaults to the template's size. It can grow in place; it cannot shrink.",
			},
			"network_ids": schema.ListAttribute{
				ElementType: types.Int64Type, Required: true,
				Validators:          []validator.List{listvalidator.ValueInt64sAre(int64validator.AtLeast(0))},
				PlanModifiers:       []planmodifier.List{listplanmodifier.RequiresReplace()},
				MarkdownDescription: "Networks to attach, one interface each, in order. Changing the list replaces the VM.",
			},
			"ssh_public_key": schema.StringAttribute{
				Optional:            true,
				PlanModifiers:       []planmodifier.String{replaceUnlessImportedString()},
				MarkdownDescription: "Public key installed for the template's default user at first boot. Changing it replaces the VM.",
			},
			"security_group_id": schema.Int64Attribute{
				Optional: true, PlanModifiers: []planmodifier.Int64{replaceUnlessImportedInt64()},
				MarkdownDescription: "Security group applied to the interfaces at create. Changing it replaces the VM; use `togglebox_security_group_attachment` to change groups in place.",
			},
			"boot_context": schema.MapAttribute{
				ElementType: types.StringType, Optional: true, Sensitive: true,
				PlanModifiers: []planmodifier.Map{replaceUnlessImportedMap()},
				MarkdownDescription: "Extra context variables for first boot, at most 32. Values cannot contain `$`: " +
					"pass a script base64-encoded as `START_SCRIPT_BASE64`. Changing it replaces the VM. Values are stored in Terraform state.",
			},
			"tags": schema.SetAttribute{
				ElementType: types.StringType, Optional: true, Computed: true,
				Validators: []validator.Set{setvalidator.ValueStringsAre(
					noOuterWhitespace,
					stringvalidator.RegexMatches(regexp.MustCompile(`^[^,]+$`), "must be non-empty and contain no commas"),
				)},
				PlanModifiers:       []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "Tags. When unset, the tags the platform assigns (location and OS) are kept.",
			},
			"external_ref": schema.StringAttribute{
				Optional: true, Computed: true, Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured()},
				MarkdownDescription: "Ownership marker stored on the VM. Defaults to `terraform:<hostname>`. " +
					"A create first looks for a VM with this marker and adopts it, which is how an interrupted apply recovers " +
					"without making a second VM. Destroy is refused unless the VM still carries it.",
			},
			"name": schema.StringAttribute{
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "The VM's name on the platform. It follows the hostname.",
			},
			"ips": schema.ListAttribute{
				ElementType: types.StringType, Computed: true,
				PlanModifiers:       []planmodifier.List{listplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "The address of each interface, in interface order. Floating IPs are not included: read them from `togglebox_floating_ip`.",
			},
			"nics": schema.ListAttribute{
				ElementType: nicType, Computed: true,
				PlanModifiers:       []planmodifier.List{listplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "Network interfaces: `id`, `network_id` and `ip`. Attachments take the `id`.",
			},
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{Create: true, Update: true, Delete: true}),
		},
	}
}

// ModifyPlan fills the default external_ref for a new VM, and marks name as
// changing when the hostname does: the platform renames the VM with it.
func (r *vmResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var ref, hostname types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("external_ref"), &ref)...)
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("hostname"), &hostname)...)
	if !req.State.Raw.IsNull() {
		var was types.String
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("hostname"), &was)...)
		if !hostname.Equal(was) {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("name"), types.StringUnknown())...)
		}
		return
	}
	if ref.IsUnknown() && !hostname.IsUnknown() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("external_ref"), "terraform:"+hostname.ValueString())...)
	}
}

func (r *vmResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m vmModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	timeout, d := m.Timeouts.Create(ctx, 30*time.Minute)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ref := m.ExternalRef.ValueString()
	if m.ExternalRef.IsUnknown() || ref == "" {
		ref = "terraform:" + m.Hostname.ValueString()
	}
	vmID, err := r.createOrAdopt(ctx, service, ref, m, &resp.Diagnostics)
	if err != nil {
		apiError(&resp.Diagnostics, "create VM "+m.Hostname.ValueString(), err)
		return
	}
	// Save the ID before anything else can fail, so a later error leaves the VM in state.
	m.ID, m.ServiceID, m.ExternalRef = types.Int64Value(int64(vmID)), types.Int64Value(int64(service)), types.StringValue(ref)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), m.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), m.ServiceID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("external_ref"), m.ExternalRef)...)

	if err := r.waitRunning(ctx, service, vmID); err != nil {
		apiError(&resp.Diagnostics, "wait for the VM to boot", err)
		return
	}
	if !m.Tags.IsUnknown() && !m.Tags.IsNull() {
		if err := r.setTags(ctx, service, vmID, m.Tags, &resp.Diagnostics); err != nil {
			apiError(&resp.Diagnostics, "set VM tags", err)
			return
		}
	}
	if !r.refresh(ctx, service, vmID, &m, &resp.Diagnostics) {
		resp.Diagnostics.AddError("VM disappeared after creation", fmt.Sprintf("VM %d was created but could not be found afterwards.", vmID))
		return
	}
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// createOrAdopt returns the VM carrying ref, creating it when there is none.
func (r *vmResource) createOrAdopt(ctx context.Context, service int, ref string, m vmModel, diags *diag.Diagnostics) (int, error) {
	var nets []int64
	diags.Append(m.NetworkIDs.ElementsAs(ctx, &nets, false)...)
	if diags.HasError() {
		return 0, errors.New("invalid configuration")
	}
	owned, err := r.client.ListVMsByRef(ctx, service, ref)
	if err != nil {
		return 0, err
	}
	switch len(owned) {
	case 0:
	case 1:
		vm := owned[0]
		slices.SortFunc(vm.Template.NICs, func(a, b tbx.NIC) int { return cmp.Compare(a.ID, b.ID) })
		var vmNets []int64
		for _, nic := range vm.Template.NICs {
			vmNets = append(vmNets, int64(nic.NetworkID))
		}
		if vm.Hostname != m.Hostname.ValueString() || int64(vm.Template.TemplateID) != m.TemplateID.ValueInt64() ||
			int64(vm.CPU) != m.CPU.ValueInt64() || int64(vm.MemoryMB) != m.Memory.ValueInt64()*1024 ||
			!slices.Equal(vmNets, nets) {
			return 0, fmt.Errorf("VM %d already carries external_ref %q with hostname %q, template %d, CPU %d, memory %d MB and networks %v, which differ from the plan; set a distinct external_ref",
				vm.ID, ref, vm.Hostname, vm.Template.TemplateID, vm.CPU, vm.MemoryMB, vmNets)
		}
		diags.AddWarning("Adopted an existing VM",
			fmt.Sprintf("VM %d already carries external_ref %q, most likely from an interrupted apply, so no new VM was created.", owned[0].ID, ref))
		return int(owned[0].ID), nil
	default:
		return 0, fmt.Errorf("%d VMs already carry external_ref %q; destroy the extras or set a different external_ref", len(owned), ref)
	}

	body := tbx.CreateVMRequest{
		TemplateID: int(m.TemplateID.ValueInt64()), Hostname: m.Hostname.ValueString(),
		CPU: int(m.CPU.ValueInt64()), Memory: int(m.Memory.ValueInt64()),
		PrimaryDiskSize: int(m.DiskSize.ValueInt64()), SSHKey: m.SSHPublicKey.ValueString(),
		ExternalRef: ref, IdempotencyKey: tbx.NewKey(),
	}
	for _, n := range nets {
		body.NetworkIDs = append(body.NetworkIDs, int(n))
	}
	if !m.SecurityGroupID.IsNull() {
		sg := int(m.SecurityGroupID.ValueInt64())
		body.SecurityGroup = &sg
	}
	if !m.BootContext.IsNull() {
		diags.Append(m.BootContext.ElementsAs(ctx, &body.BootContext, false)...)
	}
	if diags.HasError() {
		return 0, errors.New("invalid configuration")
	}

	// A non-API error means the outcome is unknown: the same key replays the same create.
	var op tbx.Operation
	for attempt := 0; ; attempt++ {
		op, err = r.client.CreateVM(ctx, service, body)
		var apiErr *tbx.Error
		if err == nil || errors.As(err, &apiErr) || attempt == 3 || ctx.Err() != nil {
			break
		}
		time.Sleep(pollInterval)
	}
	if err != nil {
		return 0, err
	}
	st, err := r.client.WaitOperation(ctx, service, op, pollInterval)
	if err != nil {
		return 0, err
	}
	if st.DestinationVMID > 0 {
		return int(st.DestinationVMID), nil
	}
	if owned, err = r.client.ListVMsByRef(ctx, service, ref); err != nil || len(owned) != 1 {
		return 0, errors.Join(fmt.Errorf("create finished without a VM ID and %d VMs carry external_ref %q", len(owned), ref), err)
	}
	return int(owned[0].ID), nil
}

func (r *vmResource) waitRunning(ctx context.Context, service, vmID int) error {
	return waitFor(ctx, "the VM to run", func() (bool, error) {
		vm, err := r.client.GetVM(ctx, service, vmID)
		var apiErr *tbx.Error
		if errors.As(err, &apiErr) { // a fresh VM can be unreadable for a moment
			return false, nil
		}
		return vm.Running(), err
	})
}

func (r *vmResource) setTags(ctx context.Context, service, vmID int, tags types.Set, diags *diag.Diagnostics) error {
	var list []string
	diags.Append(tags.ElementsAs(ctx, &list, false)...)
	return r.settle(ctx, service, func() (tbx.Operation, error) { return r.client.SetVMTags(ctx, service, vmID, list) })
}

// refresh copies the VM's readable fields into m. It reports false when the VM is gone.
func (r *vmResource) refresh(ctx context.Context, service, vmID int, m *vmModel, diags *diag.Diagnostics) bool {
	vm, err := r.client.GetVM(ctx, service, vmID)
	if errors.Is(err, tbx.ErrNotFound) {
		return false
	}
	if err != nil {
		apiError(diags, fmt.Sprintf("read VM %d", vmID), err)
		return true
	}
	if vm.MemoryMB%1024 != 0 {
		diags.AddError("VM memory is not a whole number of GB", fmt.Sprintf("VM %d has %d MB of memory.", vmID, vm.MemoryMB))
		return true
	}
	m.ID, m.ServiceID = types.Int64Value(int64(vmID)), types.Int64Value(int64(service))
	m.Name = types.StringValue(vm.Name)
	m.Hostname = types.StringValue(vm.Hostname)
	m.TemplateID = types.Int64Value(int64(vm.Template.TemplateID))
	m.CPU = types.Int64Value(int64(vm.CPU))
	m.Memory = types.Int64Value(int64(vm.MemoryMB) / 1024)
	// The marker in state is what destroy is guarded with, so a marker changed
	// behind our back must not be picked up here: only an import reads it.
	if m.ExternalRef.IsNull() || m.ExternalRef.IsUnknown() {
		m.ExternalRef = types.StringValue(vm.ExternalRef)
	}
	m.Tags = stringSet(ctx, vm.Tags, diags)
	var nets []int64
	nics, ips := []attr.Value{}, []attr.Value{}
	for _, n := range vm.Template.NICs {
		nets = append(nets, int64(n.NetworkID))
		ips = append(ips, types.StringValue(n.IP))
		nics = append(nics, types.ObjectValueMust(nicType.AttrTypes, map[string]attr.Value{
			"id": types.Int64Value(int64(n.ID)), "network_id": types.Int64Value(int64(n.NetworkID)), "ip": types.StringValue(n.IP),
		}))
	}
	m.NICs = types.ListValueMust(nicType, nics)
	m.IPs = types.ListValueMust(types.StringType, ips)
	// Keep the configured order when the same networks are attached.
	var had []int64
	m.NetworkIDs.ElementsAs(ctx, &had, false)
	sortedHad, sortedNets := slices.Sorted(slices.Values(had)), slices.Sorted(slices.Values(nets))
	if !slices.Equal(sortedHad, sortedNets) {
		m.NetworkIDs = int64List(ctx, nets, diags)
	}

	disks, boot, err := r.client.ListDisks(ctx, service, vmID)
	if err != nil {
		apiError(diags, fmt.Sprintf("read the disks of VM %d", vmID), err)
		return true
	}
	for _, disk := range disks {
		if int(disk.ID) == boot {
			m.DiskSize = types.Int64Value(int64(disk.SizeGB))
		}
	}
	return true
}

func (r *vmResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m vmModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !r.refresh(ctx, int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64()), &m, &resp.Diagnostics) {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *vmResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state vmModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout, d := plan.Timeouts.Update(ctx, 30*time.Minute)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	service, vmID := int(state.ServiceID.ValueInt64()), int(state.ID.ValueInt64())
	defer r.lockVM(vmID)()

	steps := []struct {
		doing   string
		changed bool
		send    func() (tbx.Operation, error)
	}{
		{"change the hostname", !plan.Hostname.Equal(state.Hostname), func() (tbx.Operation, error) {
			return r.client.SetHostname(ctx, service, vmID, plan.Hostname.ValueString())
		}},
		{"resize CPU and memory", !plan.CPU.Equal(state.CPU) || !plan.Memory.Equal(state.Memory), func() (tbx.Operation, error) {
			return r.client.ResizeVM(ctx, service, vmID, int(plan.CPU.ValueInt64()), int(plan.Memory.ValueInt64()))
		}},
		{"grow the boot disk", !plan.DiskSize.IsUnknown() && !plan.DiskSize.Equal(state.DiskSize), func() (tbx.Operation, error) {
			_, boot, err := r.client.ListDisks(ctx, service, vmID)
			if err != nil {
				return tbx.Operation{}, err
			}
			return r.client.ResizeDisk(ctx, service, vmID, boot, int(plan.DiskSize.ValueInt64()))
		}},
	}
	for _, step := range steps {
		if !step.changed {
			continue
		}
		if err := r.settle(ctx, service, step.send); err != nil {
			apiError(&resp.Diagnostics, step.doing, err)
			return
		}
	}
	if !plan.Tags.IsUnknown() && !plan.Tags.Equal(state.Tags) {
		if err := r.setTags(ctx, service, vmID, plan.Tags, &resp.Diagnostics); err != nil {
			apiError(&resp.Diagnostics, "set VM tags", err)
			return
		}
	}
	if !r.refresh(ctx, service, vmID, &plan, &resp.Diagnostics) {
		resp.Diagnostics.AddError("VM disappeared during update", fmt.Sprintf("VM %d could not be found after updating it.", vmID))
		return
	}
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *vmResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m vmModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	timeout, d := m.Timeouts.Delete(ctx, 20*time.Minute)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	service, vmID := int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64())

	vm, err := r.client.GetVM(ctx, service, vmID)
	if errors.Is(err, tbx.ErrNotFound) {
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("read VM %d before destroying it", vmID), err)
		return
	}
	ref := m.ExternalRef.ValueString()
	if ref == "" && vm.ExternalRef != "" {
		resp.Diagnostics.AddError("VM ownership marker changed", fmt.Sprintf("VM %d now carries external_ref %q.", vmID, vm.ExternalRef))
		return
	}
	op, err := r.client.DestroyVMPreservingVolumes(ctx, service, vmID, vm.Name, ref, tbx.NewKey())
	if err == nil {
		_, err = r.client.WaitOperation(ctx, service, op, pollInterval)
	}
	if err == nil {
		err = waitFor(ctx, "the VM to disappear", func() (bool, error) {
			_, err := r.client.GetVM(ctx, service, vmID)
			return errors.Is(err, tbx.ErrNotFound), nil
		})
	}
	if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("destroy VM %d", vmID), err)
	}
}

func (r *vmResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	ids := importIDs(req.ID, 2, "<service_id>/<vm_id>", &resp.Diagnostics)
	if ids == nil {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), ids[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), ids[1])...)
}
