package provider

import (
	"context"
	"errors"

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
)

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
		MarkdownDescription: "Manages the box's SSH key. A new key is generated on opsbox if needed. Use a single resource per box.",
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

func (r *sshKeyResource) Create(ctx context.Context, _ resource.CreateRequest, resp *resource.CreateResponse) {
	r.ensure(ctx, &resp.State, &resp.Diagnostics)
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

func (r *sshKeyResource) Read(ctx context.Context, _ resource.ReadRequest, resp *resource.ReadResponse) {
	result, err := r.client.SSHKey(ctx)
	if errors.Is(err, client.ErrNotFound) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Could not read opsbox SSH key", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, sshState(result))...)
}

func (r *sshKeyResource) Delete(ctx context.Context, _ resource.DeleteRequest, resp *resource.DeleteResponse) {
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
