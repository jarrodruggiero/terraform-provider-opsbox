package provider

import (
	"context"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/jarrodruggiero/terraform-provider-opsbox/internal/client"
)

type environmentResource struct {
	apiResource
}

var (
	_ resource.ResourceWithConfigure   = (*environmentResource)(nil)
	_ resource.ResourceWithImportState = (*environmentResource)(nil)
	_ resource.ResourceWithModifyPlan  = (*environmentResource)(nil)
)

type environmentModel struct {
	Name            types.String `tfsdk:"name"`
	Value           types.String `tfsdk:"value_wo"`
	ValueVersion    types.Int64  `tfsdk:"value_version"`
	Hidden          types.Bool   `tfsdk:"hidden"`
	EffectiveHidden types.Bool   `tfsdk:"effective_hidden"`
	Revision        types.String `tfsdk:"revision"`
	Drifted         types.Bool   `tfsdk:"drifted"`
}

func newEnvironmentResource() resource.Resource { return &environmentResource{} }

func (r *environmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_environment"
}

func (r *environmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a saved opsbox environment override. New shells and provider sessions receive the change.",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				Required:      true,
				Description:   "Name of the environment variable.",
				Validators:    []validator.String{ruleValidator{"Invalid opsbox environment override", client.ValidateEnvironmentName}},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"value_wo": schema.StringAttribute{
				Required:            true,
				WriteOnly:           true,
				Sensitive:           true,
				MarkdownDescription: "Value to send to opsbox. Leading and trailing whitespace is stripped by opsbox. After stripping, the value must be nonempty and at most 4096 characters, with no line break or control character other than tab.",
				Validators:          []validator.String{ruleValidator{"Invalid opsbox environment value", client.ValidateEnvironmentValue}},
			},
			"value_version": versionAttribute("Increase this when the desired value changes."),
			"hidden": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				MarkdownDescription: "Request that the manager hide the value. Opsbox also hides credential-like names, and a hidden value stays hidden until the saved override is deleted.",
			},
			"effective_hidden": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether opsbox hides the saved value.",
			},
			"revision": schema.StringAttribute{
				Computed:    true,
				Description: "The opaque revision of the last applied or imported value.",
			},
			"drifted": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether opsbox reported a different revision during refresh.",
			},
		},
	}
}

func (r *environmentResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var current environmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &current)...)
	if resp.Diagnostics.HasError() || !current.Drifted.ValueBool() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("revision"), types.StringUnknown())...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("effective_hidden"), types.BoolUnknown())...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("drifted"), false)...)
}

func (r *environmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.apply(ctx, req.Config, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *environmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.apply(ctx, req.Config, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *environmentResource) apply(ctx context.Context, config tfsdk.Config, plan tfsdk.Plan, state *tfsdk.State, diags *diag.Diagnostics) {
	var model environmentModel
	var value types.String
	diags.Append(plan.Get(ctx, &model)...)
	diags.Append(config.GetAttribute(ctx, path.Root("value_wo"), &value)...)
	if diags.HasError() {
		return
	}
	if value.IsNull() || value.IsUnknown() {
		diags.AddAttributeError(path.Root("value_wo"), "Unknown environment value", "The value must be available when Terraform applies the change.")
		return
	}
	result, err := r.client.PutEnvironment(ctx, model.Name.ValueString(), value.ValueString(), model.Hidden.ValueBool())
	if err != nil {
		diags.AddError("Could not write opsbox environment variable", err.Error())
		return
	}
	model.EffectiveHidden = types.BoolValue(result.Hidden)
	model.Revision = types.StringValue(result.Revision)
	model.Drifted = types.BoolValue(false)
	diags.Append(state.Set(ctx, &model)...)
}

func (r *environmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var model environmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}
	result, err := r.client.Environment(ctx, model.Name.ValueString())
	if errors.Is(err, client.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Could not read opsbox environment variable", err.Error())
		return
	}
	model.EffectiveHidden = types.BoolValue(result.Hidden)
	model.Revision, model.Drifted = observeRevision(model.Revision, result.Revision)
	if model.Hidden.ValueBool() && !result.Hidden {
		model.Drifted = types.BoolValue(true)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &model)...)
}

func (r *environmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var model environmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteEnvironment(ctx, model.Name.ValueString()); err != nil {
		resp.Diagnostics.AddError("Could not delete opsbox environment variable", err.Error())
	}
}

func (r *environmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if err := client.ValidateEnvironmentName(req.ID); err != nil {
		resp.Diagnostics.AddError("Invalid opsbox environment variable name", err.Error())
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("name"), req, resp)
}
