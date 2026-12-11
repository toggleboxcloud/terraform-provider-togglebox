package provider

import (
	"context"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func dsServiceID() schema.Int64Attribute {
	return schema.Int64Attribute{Optional: true, MarkdownDescription: "Cloud service to read. Defaults to the provider's `service_id`."}
}

func dsFilter(desc string) schema.StringAttribute {
	return schema.StringAttribute{Optional: true, MarkdownDescription: desc}
}

// matches reports whether got passes an optional exact, case-insensitive filter.
func matches(filter types.String, got string) bool {
	return filter.IsNull() || strings.EqualFold(filter.ValueString(), got)
}

// --- templates ---

type templatesDataSource struct{ dsBase }

var templateType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"id": types.Int64Type, "name": types.StringType, "location": types.StringType, "type": types.StringType,
}}

func (d *templatesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_templates"
}

func (d *templatesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The templates a VM can be created from. Filters are exact and case-insensitive. " +
			"Template IDs change when ToggleBox publishes a new build, so look one up by name instead of hard-coding it.",
		Attributes: map[string]schema.Attribute{
			"service_id": dsServiceID(),
			"name":       dsFilter("Only the template with this name, for example `Dallas - AlmaLinux 10`."),
			"location":   dsFilter("Only templates in this location, for example `Dallas`."),
			"type":       dsFilter("Only templates of this type, for example `OS`."),
			"templates": schema.ListAttribute{
				ElementType: templateType, Computed: true,
				MarkdownDescription: "Matching templates: `id`, `name`, `location` and `type`.",
			},
		},
	}
}

func (d *templatesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m struct {
		ServiceID types.Int64  `tfsdk:"service_id"`
		Name      types.String `tfsdk:"name"`
		Location  types.String `tfsdk:"location"`
		Type      types.String `tfsdk:"type"`
		Templates types.List   `tfsdk:"templates"`
	}
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	service := d.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	list, err := d.client.ListTemplates(ctx, service)
	if err != nil {
		apiError(&resp.Diagnostics, "list templates", err)
		return
	}
	out := []attr.Value{}
	for _, t := range list {
		if matches(m.Name, t.Name) && matches(m.Location, t.Location) && matches(m.Type, t.Type) {
			out = append(out, types.ObjectValueMust(templateType.AttrTypes, map[string]attr.Value{
				"id": types.Int64Value(int64(t.ID)), "name": types.StringValue(t.Name),
				"location": types.StringValue(t.Location), "type": types.StringValue(t.Type),
			}))
		}
	}
	m.Templates = types.ListValueMust(templateType, out)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// --- private networks ---

type networksDataSource struct{ dsBase }

var networkType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"id": types.Int64Type, "name": types.StringType, "dns": types.StringType, "method": types.StringType,
}}

func (d *networksDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_private_networks"
}

func (d *networksDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The service's private networks. Public networks are not listed: take a public network's ID from the client area.",
		Attributes: map[string]schema.Attribute{
			"service_id": dsServiceID(),
			"name":       dsFilter("Only networks with this name."),
			"networks": schema.ListAttribute{
				ElementType: networkType, Computed: true,
				MarkdownDescription: "Matching networks: `id`, `name`, `dns` and `method`.",
			},
		},
	}
}

func (d *networksDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m struct {
		ServiceID types.Int64  `tfsdk:"service_id"`
		Name      types.String `tfsdk:"name"`
		Networks  types.List   `tfsdk:"networks"`
	}
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	service := d.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	list, err := d.client.ListNetworks(ctx, service)
	if err != nil {
		apiError(&resp.Diagnostics, "list private networks", err)
		return
	}
	out := []attr.Value{}
	for _, n := range list {
		if matches(m.Name, n.Name) {
			out = append(out, types.ObjectValueMust(networkType.AttrTypes, map[string]attr.Value{
				"id": types.Int64Value(int64(n.ID)), "name": types.StringValue(n.Name),
				"dns": types.StringValue(n.DNS), "method": types.StringValue(n.Method),
			}))
		}
	}
	m.Networks = types.ListValueMust(networkType, out)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// --- security groups ---

type securityGroupsDataSource struct{ dsBase }

var groupType = types.ObjectType{AttrTypes: map[string]attr.Type{"id": types.Int64Type, "name": types.StringType}}

func (d *securityGroupsDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_security_groups"
}

func (d *securityGroupsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The security groups the service can use, including the platform's default group.",
		Attributes: map[string]schema.Attribute{
			"service_id": dsServiceID(),
			"name":       dsFilter("Only groups with this name."),
			"security_groups": schema.ListAttribute{
				ElementType: groupType, Computed: true,
				MarkdownDescription: "Matching groups: `id` and `name`.",
			},
		},
	}
}

func (d *securityGroupsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m struct {
		ServiceID      types.Int64  `tfsdk:"service_id"`
		Name           types.String `tfsdk:"name"`
		SecurityGroups types.List   `tfsdk:"security_groups"`
	}
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	service := d.service(m.ServiceID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	list, err := d.client.ListSecurityGroups(ctx, service)
	if err != nil {
		apiError(&resp.Diagnostics, "list security groups", err)
		return
	}
	out := []attr.Value{}
	for _, g := range list {
		if matches(m.Name, g.Name) {
			out = append(out, types.ObjectValueMust(groupType.AttrTypes, map[string]attr.Value{
				"id": types.Int64Value(int64(g.ID)), "name": types.StringValue(g.Name),
			}))
		}
	}
	m.SecurityGroups = types.ListValueMust(groupType, out)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
