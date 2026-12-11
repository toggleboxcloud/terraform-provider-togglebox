package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

type backupScheduleResource struct{ base }

var _ resource.ResourceWithImportState = &backupScheduleResource{}

type backupScheduleModel struct {
	ServiceID    types.Int64 `tfsdk:"service_id"`
	VMID         types.Int64 `tfsdk:"vm_id"`
	DailyCount   types.Int64 `tfsdk:"daily_count"`
	DailyHour    types.Int64 `tfsdk:"daily_hour"`
	WeeklyCount  types.Int64 `tfsdk:"weekly_count"`
	WeeklyDOW    types.Int64 `tfsdk:"weekly_dow"`
	WeeklyHour   types.Int64 `tfsdk:"weekly_hour"`
	MonthlyCount types.Int64 `tfsdk:"monthly_count"`
}

func (r *backupScheduleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_backup_schedule"
}

func (r *backupScheduleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	field := func(desc string, max int64) schema.Int64Attribute {
		return schema.Int64Attribute{
			Optional: true, Computed: true, Default: int64default.StaticInt64(0),
			Validators: []validator.Int64{int64validator.Between(0, max)}, MarkdownDescription: desc,
		}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "The automatic backup schedule of one VM. Destroying it turns automatic backups off; existing backups are kept. Hours and the weekday are UTC.",
		Attributes: map[string]schema.Attribute{
			"service_id":    serviceIDAttribute(),
			"vm_id":         requiredID("VM the schedule belongs to."),
			"daily_count":   field("Daily backups to keep. `0` turns daily backups off.", 365),
			"daily_hour":    field("Hour of the daily backup, 0 to 23 UTC.", 23),
			"weekly_count":  field("Weekly backups to keep. `0` turns weekly backups off.", 365),
			"weekly_dow":    field("Weekday of the weekly backup, 0 (Sunday) to 6.", 6),
			"weekly_hour":   field("Hour of the weekly backup, 0 to 23 UTC.", 23),
			"monthly_count": field("Monthly backups to keep. `0` turns monthly backups off.", 365),
		},
	}
}

func (m *backupScheduleModel) schedule() tbx.BackupSchedule {
	return tbx.BackupSchedule{
		DailyCount: tbx.Int(m.DailyCount.ValueInt64()), DailyHour: tbx.Int(m.DailyHour.ValueInt64()),
		WeeklyCount: tbx.Int(m.WeeklyCount.ValueInt64()), WeeklyDOW: tbx.Int(m.WeeklyDOW.ValueInt64()), WeeklyHour: tbx.Int(m.WeeklyHour.ValueInt64()),
		MonthlyCount: tbx.Int(m.MonthlyCount.ValueInt64()),
	}
}

func (r *backupScheduleResource) write(ctx context.Context, plan *backupScheduleModel, service int) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	defer r.lockVM(int(plan.VMID.ValueInt64()))()
	return r.client.SetBackupSchedule(ctx, service, int(plan.VMID.ValueInt64()), plan.schedule(), pollInterval)
}

func (r *backupScheduleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m backupScheduleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.write(ctx, &m, service); err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("set the backup schedule of VM %d", m.VMID.ValueInt64()), err)
		return
	}
	m.ServiceID = types.Int64Value(int64(service))
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *backupScheduleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m backupScheduleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	service, vmID := int(m.ServiceID.ValueInt64()), int(m.VMID.ValueInt64())
	s, err := r.client.GetBackupSchedule(ctx, service, vmID)
	if err != nil {
		if _, gerr := r.client.GetVM(ctx, service, vmID); errors.Is(gerr, tbx.ErrNotFound) {
			resp.State.RemoveResource(ctx)
			return
		}
		apiError(&resp.Diagnostics, fmt.Sprintf("read the backup schedule of VM %d", vmID), err)
		return
	}
	if !s.Enabled {
		resp.State.RemoveResource(ctx)
		return
	}
	m.DailyCount, m.WeeklyCount, m.MonthlyCount = types.Int64Value(int64(s.DailyCount)), types.Int64Value(int64(s.WeeklyCount)), types.Int64Value(int64(s.MonthlyCount))
	// The API forgets the hour and weekday of a tier that is off, so keep the configured ones.
	if s.DailyCount > 0 {
		m.DailyHour = types.Int64Value(int64(s.DailyHour))
	}
	if s.WeeklyCount > 0 {
		m.WeeklyDOW, m.WeeklyHour = types.Int64Value(int64(s.WeeklyDOW)), types.Int64Value(int64(s.WeeklyHour))
	}
	for _, v := range []*types.Int64{&m.DailyHour, &m.WeeklyDOW, &m.WeeklyHour} {
		if v.IsNull() { // after an import
			*v = types.Int64Value(0)
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *backupScheduleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m backupScheduleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.write(ctx, &m, int(m.ServiceID.ValueInt64())); err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("set the backup schedule of VM %d", m.VMID.ValueInt64()), err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *backupScheduleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m backupScheduleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	service, vmID := int(m.ServiceID.ValueInt64()), int(m.VMID.ValueInt64())
	defer r.lockVM(vmID)()
	if err := r.client.DisableBackupSchedule(ctx, service, vmID, pollInterval); err != nil {
		if _, gerr := r.client.GetVM(ctx, service, vmID); errors.Is(gerr, tbx.ErrNotFound) {
			return
		}
		apiError(&resp.Diagnostics, fmt.Sprintf("turn off the backup schedule of VM %d", vmID), err)
	}
}

func (r *backupScheduleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importAttachment(ctx, req, resp, "vm_id")
}
