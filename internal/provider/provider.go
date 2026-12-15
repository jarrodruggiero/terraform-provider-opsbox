// Package provider maps Terraform resources to the opsbox provisioning API.
package provider

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/jarrodruggiero/terraform-provider-opsbox/internal/client"
)

const Address = "registry.terraform.io/jarrodruggiero/opsbox"

type opsboxProvider struct {
	version string
}

var _ provider.Provider = (*opsboxProvider)(nil)

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &opsboxProvider{version: version}
	}
}

type providerModel struct {
	Endpoint          types.String `tfsdk:"endpoint"`
	APIToken          types.String `tfsdk:"api_token"`
	AllowInsecureHTTP types.Bool   `tfsdk:"allow_insecure_http"`
}

func (p *opsboxProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "opsbox"
	resp.Version = p.version
}

func (p *opsboxProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Provision files, environment variables, and the SSH key on an opsbox instance.",
		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Base URL for the opsbox manager, for example `https://opsbox.example.com`. Defaults to `OPSBOX_ENDPOINT`.",
			},
			"api_token": schema.StringAttribute{
				Optional:            true,
				Sensitive:           true,
				MarkdownDescription: "Random bearer token for the provisioning API: 43 to 256 characters before optional padding, not all the same character. Defaults to `OPSBOX_API_TOKEN`.",
			},
			"allow_insecure_http": schema.BoolAttribute{
				Optional:            true,
				MarkdownDescription: "Allow HTTP for localhost or a loopback IP address. Remote endpoints require HTTPS through a proxy that opsbox trusts. Defaults to `OPSBOX_ALLOW_INSECURE_HTTP` or false.",
			},
		},
	}
}

func (p *opsboxProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var model providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if model.Endpoint.IsUnknown() {
		resp.Diagnostics.AddAttributeError(path.Root("endpoint"), "Unknown opsbox endpoint", "The endpoint must be known when Terraform configures the provider.")
	}
	if model.APIToken.IsUnknown() {
		resp.Diagnostics.AddAttributeError(path.Root("api_token"), "Unknown opsbox API token", "Use a token that is available when Terraform configures the provider.")
	}
	if model.AllowInsecureHTTP.IsUnknown() {
		resp.Diagnostics.AddAttributeError(path.Root("allow_insecure_http"), "Unknown HTTP setting", "The HTTP setting must be known when Terraform configures the provider.")
	}
	if resp.Diagnostics.HasError() {
		return
	}

	endpoint := strings.TrimSpace(model.Endpoint.ValueString())
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("OPSBOX_ENDPOINT"))
	}
	token := strings.TrimSpace(model.APIToken.ValueString())
	if token == "" {
		token = strings.TrimSpace(os.Getenv("OPSBOX_API_TOKEN"))
	}
	if endpoint == "" {
		resp.Diagnostics.AddAttributeError(path.Root("endpoint"), "Missing opsbox endpoint",
			"Set endpoint in the provider configuration or the OPSBOX_ENDPOINT environment variable.")
	}
	if token == "" {
		resp.Diagnostics.AddAttributeError(path.Root("api_token"), "Missing opsbox API token",
			"Set api_token in the provider configuration or the OPSBOX_API_TOKEN environment variable.")
	}
	if resp.Diagnostics.HasError() {
		return
	}
	allowHTTP := model.AllowInsecureHTTP.ValueBool()
	if setting := strings.TrimSpace(os.Getenv("OPSBOX_ALLOW_INSECURE_HTTP")); model.AllowInsecureHTTP.IsNull() && setting != "" {
		var err error
		allowHTTP, err = strconv.ParseBool(setting)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("allow_insecure_http"), "Invalid HTTP setting", "OPSBOX_ALLOW_INSECURE_HTTP must be a boolean.")
			return
		}
	}

	c, err := client.New(client.Config{
		Endpoint:          endpoint,
		APIToken:          token,
		AllowInsecureHTTP: allowHTTP,
		UserAgent:         fmt.Sprintf("terraform-provider-opsbox/%s (terraform %s)", p.version, req.TerraformVersion),
	})
	if err != nil {
		resp.Diagnostics.AddError("Invalid opsbox configuration", err.Error())
		return
	}
	resp.ResourceData = c
}

func (p *opsboxProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{newFileResource, newEnvironmentResource, newSSHKeyResource}
}

func (p *opsboxProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return nil
}
