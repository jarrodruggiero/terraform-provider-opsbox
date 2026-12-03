package provider

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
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
		MarkdownDescription: "Manages a provisioning API credential file. The opsbox server controls the upload limit.",
		Attributes: map[string]schema.Attribute{
			"path": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "One of `.kube/config`, `.talos/config`, `.terraform.d/credentials.tfrc.json`, or `.config/local-llm/key`.",
				Validators:          []validator.String{ruleValidator{"Unsupported opsbox file path", client.ValidatePath}},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"content_wo": schema.StringAttribute{
				Optional:            true,
				Sensitive:           true,
				WriteOnly:           true,
				MarkdownDescription: "Text to upload. Use exactly one of content_wo and content_base64_wo. Empty contents are refused.",
				Validators:          []validator.String{ruleValidator{"Empty opsbox file", refuseEmptyContents}},
			},
			"content_base64_wo": schema.StringAttribute{
				Optional:            true,
				Sensitive:           true,
				WriteOnly:           true,
				MarkdownDescription: "Base64-encoded bytes, such as the result of filebase64(). Empty contents are refused.",
				Validators:          []validator.String{ruleValidator{"Empty opsbox file", refuseEmptyContents}},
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
	if req.Plan.Raw.IsNull() {
		return
	}
	if !req.State.Raw.IsNull() {
		var current fileModel
		resp.Diagnostics.Append(req.State.Get(ctx, &current)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if current.Drifted.ValueBool() {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("revision"), types.StringUnknown())...)
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("size"), types.Int64Unknown())...)
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("drifted"), false)...)
		} else if req.Plan.Raw.Equal(req.State.Raw) {
			return
		}
	}
	if resp.Diagnostics.HasError() || r.client == nil {
		return
	}
	content, attr, known := readFileContent(ctx, req.Config, &resp.Diagnostics)
	if !known {
		return
	}
	limit, err := r.client.FileSizeLimit(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Could not read opsbox upload limit", err.Error())
		return
	}
	if int64(len(content)) > limit {
		resp.Diagnostics.AddAttributeError(attr, "File exceeds the opsbox upload limit",
			fmt.Sprintf("The file contains %d bytes and this opsbox accepts up to %d bytes per upload.", len(content), limit))
	}
}

func (r *fileResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.apply(ctx, req.Config, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *fileResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.apply(ctx, req.Config, req.Plan, &resp.State, &resp.Diagnostics)
}

// opsbox accepts an empty upload, but from Terraform one is far more likely an
// unset variable than an intent, and it would empty a credential file on the
// box. Removing the resource is how to remove the file. Terraform runs the
// validators again in the plan it makes during apply, so this also catches
// contents first known then.
const emptyContents = "The contents are empty, so applying would leave an empty file on the box. To remove the file, remove the resource."

func refuseEmptyContents(value string) error {
	if value == "" {
		return errors.New(emptyContents)
	}
	return nil
}

func readFileContent(ctx context.Context, config tfsdk.Config, diags *diag.Diagnostics) ([]byte, path.Path, bool) {
	var text, encoded types.String
	textAttr, encodedAttr := path.Root("content_wo"), path.Root("content_base64_wo")
	diags.Append(config.GetAttribute(ctx, textAttr, &text)...)
	diags.Append(config.GetAttribute(ctx, encodedAttr, &encoded)...)
	attr := textAttr
	if !encoded.IsNull() {
		attr = encodedAttr
	}
	if diags.HasError() || text.IsUnknown() || encoded.IsUnknown() {
		return nil, attr, false
	}
	if text.IsNull() == encoded.IsNull() {
		diags.AddError("Invalid file contents", "Provide one value in content_wo or content_base64_wo.")
		return nil, attr, false
	}
	content := []byte(text.ValueString())
	if !encoded.IsNull() {
		var err error
		content, err = base64.StdEncoding.Strict().DecodeString(encoded.ValueString())
		if err != nil {
			diags.AddAttributeError(attr, "Invalid base64", "Supply standard base64-encoded file data.")
			return nil, attr, false
		}
	}
	// Base64 that is only line breaks decodes to nothing, even in strict mode,
	// so the validators can't see it as empty. Check the bytes.
	if len(content) == 0 {
		diags.AddAttributeError(attr, "Empty opsbox file", emptyContents)
		return nil, attr, false
	}
	return content, attr, true
}

func (r *fileResource) apply(ctx context.Context, config tfsdk.Config, plan tfsdk.Plan, state *tfsdk.State, diags *diag.Diagnostics) {
	var model fileModel
	diags.Append(plan.Get(ctx, &model)...)
	if diags.HasError() {
		return
	}
	content, attr, known := readFileContent(ctx, config, diags)
	if diags.HasError() {
		return
	}
	if !known {
		diags.AddAttributeError(attr, "Unknown file contents", "The file contents must be available when Terraform applies the change.")
		return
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

// unmanagedPath reports a path that provider v0.1.0 could manage but the API no
// longer provisions. Read and Delete let it go, so the workspace can still plan.
func unmanagedPath(path string, diags *diag.Diagnostics) bool {
	if client.ValidatePath(path) == nil {
		return false
	}
	diags.AddWarning("opsbox no longer provisions this file",
		fmt.Sprintf("Terraform stopped managing %s and left the file on the box. Manage it in the signed-in manager.", path))
	return true
}

func (r *fileResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var model fileModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if unmanagedPath(model.Path.ValueString(), &resp.Diagnostics) {
		resp.State.RemoveResource(ctx)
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
	if resp.Diagnostics.HasError() || unmanagedPath(model.Path.ValueString(), &resp.Diagnostics) {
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
