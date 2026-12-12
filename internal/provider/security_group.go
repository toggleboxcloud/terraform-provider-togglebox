package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

type securityGroupResource struct{ base }

var _ resource.ResourceWithImportState = &securityGroupResource{}

type securityGroupModel struct {
	ID        types.Int64  `tfsdk:"id"`
	ServiceID types.Int64  `tfsdk:"service_id"`
	Name      types.String `tfsdk:"name"`
	Rules     types.Set    `tfsdk:"rules"`
}

type ruleModel struct {
	Direction types.String `tfsdk:"direction"`
	Protocol  types.String `tfsdk:"protocol"`
	Source    types.String `tfsdk:"source"`
	Port      types.String `tfsdk:"port"`
	ICMPType  types.Int64  `tfsdk:"icmp_type"`
}

var ruleType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"direction": types.StringType, "protocol": types.StringType, "source": types.StringType,
	"port": types.StringType, "icmp_type": types.Int64Type,
}}

func (r *securityGroupResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_security_group"
}

func (r *securityGroupResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A security group: a set of firewall rules that interfaces can share.\n\n" +
			"A source matches when it covers the same addresses, so `10.0.0.5` and `10.0.0.5/32` are the same source. " +
			"An older API that does not return sources leaves `source` unchecked for drift, and an import there reads every source as empty.",
		Attributes: map[string]schema.Attribute{
			"id":         idAttribute("Security group"),
			"service_id": serviceIDAttribute(),
			"name":       schema.StringAttribute{Required: true, Validators: []validator.String{noOuterWhitespace}, MarkdownDescription: "Name. Renamed in place."},
			"rules": schema.SetNestedAttribute{
				Required:            true,
				MarkdownDescription: "The complete rule set. An update replaces every rule.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"direction": schema.StringAttribute{
						Required: true, Validators: []validator.String{stringvalidator.OneOf("inbound", "outbound")},
						MarkdownDescription: "`inbound` or `outbound`.",
					},
					"protocol": schema.StringAttribute{
						Required: true, Validators: []validator.String{stringvalidator.OneOf("TCP", "UDP", "ALL", "ICMP", "ICMPv6", "IPSEC")},
						MarkdownDescription: "`TCP`, `UDP`, `ALL`, `ICMP`, `ICMPv6` or `IPSEC`.",
					},
					"source": schema.StringAttribute{
						Optional:            true,
						MarkdownDescription: "Peer address: an IP, a CIDR (`198.51.100.0/24`) or a first-last range. Omit for any address.",
					},
					"port": schema.StringAttribute{
						Optional:            true,
						MarkdownDescription: "Port (`22`) or range (`1000:2000`). TCP and UDP only; omit for all ports.",
					},
					"icmp_type": schema.Int64Attribute{
						Optional: true, Validators: []validator.Int64{int64validator.Between(0, 255)},
						MarkdownDescription: "ICMP type, 0 to 255. ICMP and ICMPv6 only.",
					},
				}},
			},
		},
	}
}

func rulesFromSet(ctx context.Context, set types.Set, diags *diag.Diagnostics) []tbx.SGRule {
	var models []ruleModel
	diags.Append(set.ElementsAs(ctx, &models, false)...)
	rules := make([]tbx.SGRule, 0, len(models))
	for _, m := range models {
		rule := tbx.SGRule{Direction: m.Direction.ValueString(), Protocol: m.Protocol.ValueString(), Source: m.Source.ValueString(), Port: m.Port.ValueString()}
		if !m.ICMPType.IsNull() {
			n := int(m.ICMPType.ValueInt64())
			rule.ICMPType = &n
		}
		rules = append(rules, rule)
	}
	return rules
}

func rulesToSet(rules []tbx.SGRule) types.Set {
	values := make([]attr.Value, 0, len(rules))
	for _, rule := range rules {
		m := map[string]attr.Value{
			"direction": types.StringValue(rule.Direction), "protocol": types.StringValue(rule.Protocol),
			"source": types.StringNull(), "port": types.StringNull(), "icmp_type": types.Int64Null(),
		}
		if rule.Source != "" {
			m["source"] = types.StringValue(rule.Source)
		}
		if rule.Port != "" {
			m["port"] = types.StringValue(rule.Port)
		}
		if rule.ICMPType != nil {
			m["icmp_type"] = types.Int64Value(int64(*rule.ICMPType))
		}
		values = append(values, types.ObjectValueMust(ruleType.AttrTypes, m))
	}
	return types.SetValueMust(ruleType, values)
}

// read refreshes m. When the remote rules match the ones in m, m keeps its
// own, so a source keeps the spelling the configuration gave it.
func (r *securityGroupResource) read(ctx context.Context, m *securityGroupModel, diags *diag.Diagnostics) error {
	g, err := r.client.GetSecurityGroup(ctx, int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64()))
	if err != nil {
		return err
	}
	m.Name = types.StringValue(g.Name)
	if m.Rules.IsNull() || !tbx.SameRules(g.Rules, rulesFromSet(ctx, m.Rules, diags)) {
		m.Rules = rulesToSet(g.Rules)
	}
	return nil
}

func (r *securityGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m securityGroupModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	service := r.service(m.ServiceID, &resp.Diagnostics)
	rules := rulesFromSet(ctx, m.Rules, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	defer r.lockService(service)()
	g, err := r.client.CreateSecurityGroup(ctx, service, m.Name.ValueString(), rules)
	if err != nil {
		apiError(&resp.Diagnostics, "create security group "+m.Name.ValueString(), err)
		return
	}
	m.ID, m.ServiceID = types.Int64Value(int64(g.ID)), types.Int64Value(int64(service))
	if !tbx.SameRules(g.Rules, rules) {
		resp.Diagnostics.AddError("Security group rules differ from the configuration",
			fmt.Sprintf("Security group %d was created, but its rules read back differently. Run plan to see the difference.", g.ID))
		m.Rules = rulesToSet(g.Rules)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *securityGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m securityGroupModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.read(ctx, &m, &resp.Diagnostics); errors.Is(err, tbx.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	} else if err != nil {
		apiError(&resp.Diagnostics, fmt.Sprintf("read security group %d", m.ID.ValueInt64()), err)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *securityGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state securityGroupModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	service, id := int(state.ServiceID.ValueInt64()), int(state.ID.ValueInt64())
	if !plan.Name.Equal(state.Name) {
		if err := r.client.RenameSecurityGroup(ctx, service, id, plan.Name.ValueString()); err != nil {
			apiError(&resp.Diagnostics, "rename the security group", err)
			return
		}
	}
	if !plan.Rules.Equal(state.Rules) {
		if err := r.client.UpdateSecurityGroupRules(ctx, service, id, rulesFromSet(ctx, plan.Rules, &resp.Diagnostics)); err != nil {
			apiError(&resp.Diagnostics, "update the security group's rules", err)
			return
		}
	}
	plan.ID, plan.ServiceID = state.ID, state.ServiceID
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *securityGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m securityGroupModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteSecurityGroup(ctx, int(m.ServiceID.ValueInt64()), int(m.ID.ValueInt64())); err != nil && !errors.Is(err, tbx.ErrNotFound) {
		apiError(&resp.Diagnostics, fmt.Sprintf("delete security group %d", m.ID.ValueInt64()), err)
	}
}

func (r *securityGroupResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	ids := importIDs(req.ID, 2, "<service_id>/<security_group_id>", &resp.Diagnostics)
	if ids == nil {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("service_id"), ids[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), ids[1])...)
}
