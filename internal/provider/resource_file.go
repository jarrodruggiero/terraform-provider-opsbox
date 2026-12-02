package provider

import (
	"context"
	"encoding/base64"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/jarrodruggiero/terraform-provider-opsbox/internal/client"
)

type fileResource struct {
	apiResource
}

var (
	_ resource.ResourceWithConfigure        = (*fileResource)(nil)
	_ resource.ResourceWithConfigValidators = (*fileResource)(nil)
	_ resource.ResourceWithImportState      = (*fileResource)(nil)
	_ resource.ResourceWithModifyPlan       = (*fileResource)(nil)
)

type fileModel struct {
	Path           types.String `tfsdk:"path"`
	Content        types.String `tfsdk:"content_wo"`
	ContentBase64  types.String `tfsdk:"content_base64_wo"`
	ContentVersion types.Int64  `tfsdk:"content_version"`
	Size           types.Int64  `tfsdk:"size"`
	Revision       types.String `tfsdk:"revision"`
	Drifted        types.Bool   `tfsdk:"drifted"`
}

func newFileResource() resource.Resource { return &fileResource{} }

func (r *fileResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_file"
}

func (r *fileResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a file of up to 1 MiB under the opsbox user's home directory.",
		Attributes: map[string]schema.Attribute{
			"path": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Home-relative path, for example `.kube/config`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"content_wo": schema.StringAttribute{
				Optional:            true,
				Sensitive:           true,
				WriteOnly:           true,
				MarkdownDescription: "Text to upload. Use exactly one of content_wo and content_base64_wo.",
			},
			"content_base64_wo": schema.StringAttribute{
				Optional:            true,
				Sensitive:           true,
				WriteOnly:           true,
				MarkdownDescription: "Base64-encoded bytes, such as the result of filebase64().",
			},
			"content_version": versionAttribute("Increase this when the desired file contents change."),
			"size": schema.Int64Attribute{
				Computed:    true,
				Description: "File size in bytes.",
			},
			"revision": schema.StringAttribute{
				Computed:    true,
				Description: "The opaque revision of the last applied or imported content.",
			},
			"drifted": schema.BoolAttribute{
				Computed:    true,
				Description: "Whether opsbox reported a different revision during refresh.",
			},
		},
	}
}

func (r *fileResource) ConfigValidators(context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.ExactlyOneOf(path.MatchRoot("content_wo"), path.MatchRoot("content_base64_wo")),
	}
}

func (r *fileResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var current fileModel
	resp.Diagnostics.Append(req.State.Get(ctx, &current)...)
	if resp.Diagnostics.HasError() || !current.Drifted.ValueBool() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("revision"), types.StringUnknown())...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("size"), types.Int64Unknown())...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("drifted"), false)...)
}

func (r *fileResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.apply(ctx, req.Config, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *fileResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.apply(ctx, req.Config, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *fileResource) apply(ctx context.Context, config tfsdk.Config, plan tfsdk.Plan, state *tfsdk.State, diags *diag.Diagnostics) {
	var model fileModel
	var text, encoded types.String
	diags.Append(plan.Get(ctx, &model)...)
	diags.Append(config.GetAttribute(ctx, path.Root("content_wo"), &text)...)
	diags.Append(config.GetAttribute(ctx, path.Root("content_base64_wo"), &encoded)...)
	if diags.HasError() {
		return
	}
	if text.IsUnknown() || encoded.IsUnknown() || text.IsNull() == encoded.IsNull() {
		diags.AddError("Invalid file contents", "Provide one known value in content_wo or content_base64_wo.")
		return
	}
	content := []byte(text.ValueString())
	if !encoded.IsNull() {
		var err error
		content, err = base64.StdEncoding.Strict().DecodeString(encoded.ValueString())
		if err != nil {
			diags.AddAttributeError(path.Root("content_base64_wo"), "Invalid base64", "Supply standard base64-encoded file data.")
			return
		}
	}

	result, err := r.client.PutFile(ctx, model.Path.ValueString(), content)
	if err != nil {
		diags.AddError("Could not write opsbox file", err.Error())
		return
	}
	model.Size = types.Int64Value(result.Size)
	model.Revision = types.StringValue(result.Revision)
	model.Drifted = types.BoolValue(false)
	diags.Append(state.Set(ctx, &model)...)
}

func (r *fileResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var model fileModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}
	result, err := r.client.File(ctx, model.Path.ValueString())
	if errors.Is(err, client.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Could not read opsbox file", err.Error())
		return
	}
	model.Size = types.Int64Value(result.Size)
	model.Revision, model.Drifted = observeRevision(model.Revision, result.Revision)
	resp.Diagnostics.Append(resp.State.Set(ctx, &model)...)
}

func (r *fileResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var model fileModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.DeleteFile(ctx, model.Path.ValueString()); err != nil {
		resp.Diagnostics.AddError("Could not delete opsbox file", err.Error())
	}
}

func (r *fileResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if err := client.ValidatePath(req.ID); err != nil {
		resp.Diagnostics.AddError("Invalid opsbox file path", err.Error())
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("path"), req, resp)
}
