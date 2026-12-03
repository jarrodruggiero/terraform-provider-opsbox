package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/jarrodruggiero/terraform-provider-opsbox/internal/client"
)

type apiResource struct {
	client *client.Client
}

func (r *apiResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Invalid opsbox API client", "The provider did not supply a compatible client.")
		return
	}
	r.client = c
}

func versionAttribute(description string) schema.Int64Attribute {
	return schema.Int64Attribute{
		Required:            true,
		MarkdownDescription: description,
		Validators:          []validator.Int64{int64validator.AtLeast(1)},
	}
}

func observeRevision(lastApplied types.String, observed string) (types.String, types.Bool) {
	if lastApplied.IsNull() {
		return types.StringValue(observed), types.BoolValue(false)
	}
	return lastApplied, types.BoolValue(lastApplied.ValueString() != observed)
}

// Validate identifiers during terraform validate and plan, and again in the
// client when an identifier first becomes known during apply.
type identifierValidator struct {
	description string
	check       func(string) error
}

func (v identifierValidator) Description(context.Context) string         { return v.description }
func (v identifierValidator) MarkdownDescription(context.Context) string { return v.description }

func (v identifierValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if err := v.check(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, v.description, err.Error())
	}
}
