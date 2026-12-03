package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/jarrodruggiero/terraform-provider-opsbox/internal/client"
)

const sshKeyID = "ssh-key"

type sshKeyResource struct {
	apiResource
}

var (
	_ resource.ResourceWithConfigure   = (*sshKeyResource)(nil)
	_ resource.ResourceWithImportState = (*sshKeyResource)(nil)
	_ resource.ResourceWithModifyPlan  = (*sshKeyResource)(nil)
)

// existingKeyAdvice says what to do when the box already has a key: it was made
// outside Terraform or replaced there, or an earlier apply was interrupted after
// the box generated it.
func existingKeyAdvice(fingerprint string) string {
	return fmt.Sprintf("Terraform generates the key and won't adopt one, because destroying the resource deletes it. "+
		"Applies fail until you import the existing key (%s) with the ID %q, or remove the resource or the key. "+
		"Import it too if an earlier apply was interrupted after the box generated it.", fingerprint, sshKeyID)
}

type sshKeyModel struct {
	ID          types.String `tfsdk:"id"`
	PublicKey   types.String `tfsdk:"public_key"`
	Fingerprint types.String `tfsdk:"fingerprint"`
}

func newSSHKeyResource() resource.Resource { return &sshKeyResource{} }

func (r *sshKeyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ssh_key"
}

func (r *sshKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Generates the box's SSH key on opsbox and manages it. Destroying the resource deletes the key pair. " +
			"If the box already has a key, the plan warns and applies fail until you import it with the ID `ssh-key`. " +
			"A key replaced outside Terraform is never deleted. Use a single resource per box.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Singleton identifier `ssh-key`, also used for import.",
			},
			"public_key": schema.StringAttribute{
				Computed:    true,
				Description: "The OpenSSH public key.",
			},
			"fingerprint": schema.StringAttribute{
				Computed:    true,
				Description: "The OpenSSH SHA-256 fingerprint.",
			},
		},
	}
}

// Create generates a key and never adopts one: destroying the resource deletes the
// key, and a private key made outside Terraform may be trusted elsewhere and can't
// be recovered. Import is how Terraform takes on an existing key.
func (r *sshKeyResource) Create(ctx context.Context, _ resource.CreateRequest, resp *resource.CreateResponse) {
	existing, err := r.client.SSHKey(ctx)
	if err == nil {
		resp.Diagnostics.AddError("opsbox already has an SSH key", existingKeyAdvice(existing.Fingerprint))
		return
	}
	if !errors.Is(err, client.ErrNotFound) {
		resp.Diagnostics.AddError("Could not read opsbox SSH key", err.Error())
		return
	}
	r.ensure(ctx, &resp.State, &resp.Diagnostics)
}

// ModifyPlan warns at plan time when a create will meet an existing key. Only a
// warning: an error would also stop the plan Terraform runs before a destroy.
func (r *sshKeyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || r.client == nil {
		return
	}
	if existing, err := r.client.SSHKey(ctx); err == nil {
		resp.Diagnostics.AddWarning("opsbox already has an SSH key", existingKeyAdvice(existing.Fingerprint))
	}
}

func (r *sshKeyResource) Update(ctx context.Context, _ resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.ensure(ctx, &resp.State, &resp.Diagnostics)
}

func (r *sshKeyResource) ensure(ctx context.Context, state *tfsdk.State, diags *diag.Diagnostics) {
	result, err := r.client.EnsureSSHKey(ctx)
	if err != nil {
		diags.AddError("Could not ensure opsbox SSH key", err.Error())
		return
	}
	diags.Append(state.Set(ctx, sshState(result))...)
}

func (r *sshKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var model sshKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}
	result, err := r.client.SSHKey(ctx)
	if errors.Is(err, client.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Could not read opsbox SSH key", err.Error())
		return
	}
	// An import records only the ID, so there is nothing to compare until then.
	if !model.Fingerprint.IsNull() && model.Fingerprint.ValueString() != result.Fingerprint {
		resp.Diagnostics.AddWarning("opsbox SSH key replaced outside Terraform",
			fmt.Sprintf("The box's key changed from %s to %s. Terraform stopped managing it and won't delete it. "+
				"While the resource stays in the configuration, applies fail until you import the key with the ID %q.",
				model.Fingerprint.ValueString(), result.Fingerprint, sshKeyID))
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, sshState(result))...)
}

// Delete checks the fingerprint again because a destroy with -refresh=false skips Read.
func (r *sshKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var model sshKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}
	current, err := r.client.SSHKey(ctx)
	if errors.Is(err, client.ErrNotFound) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Could not read opsbox SSH key", err.Error())
		return
	}
	if current.Fingerprint != model.Fingerprint.ValueString() {
		resp.Diagnostics.AddWarning("opsbox SSH key replaced outside Terraform",
			fmt.Sprintf("The box's key is now %s, not the key Terraform managed, so Terraform left it on the box.", current.Fingerprint))
		return
	}
	if err := r.client.DeleteSSHKey(ctx); err != nil {
		resp.Diagnostics.AddError("Could not delete opsbox SSH key", err.Error())
	}
}

func (r *sshKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID != sshKeyID {
		resp.Diagnostics.AddError("Invalid opsbox SSH key ID", "Use ssh-key as the import ID.")
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

func sshState(key client.SSHKey) sshKeyModel {
	return sshKeyModel{
		ID:          types.StringValue(sshKeyID),
		PublicKey:   types.StringValue(key.PublicKey),
		Fingerprint: types.StringValue(key.Fingerprint),
	}
}
