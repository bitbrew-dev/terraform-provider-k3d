// Package provider implements the k3d Terraform provider.
package provider

import (
	"context"
	"fmt"
	"os"
	"regexp"

	"github.com/bitbrew-dev/terraform-provider-k3d/internal/kube"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	typeName      = "k3d"
	dockerHostEnv = "DOCKER_HOST"
	kubeconfigEnv = "K3D_KUBECONFIG"
)

var dockerHostPattern = regexp.MustCompile(`^(unix|tcp|ssh)://.+`)

var _ provider.Provider = (*K3dProvider)(nil)

// K3dProvider is the Terraform provider for k3d clusters and their workloads.
type K3dProvider struct {
	version string
}

type providerModel struct {
	DockerHost types.String `tfsdk:"docker_host"`
	Kubeconfig types.String `tfsdk:"kubeconfig"`
}

// New returns a constructor for the provider at the given version.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &K3dProvider{version: version}
	}
}

// Metadata returns the provider type name and version.
func (p *K3dProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = typeName
	resp.Version = p.version
}

// Schema defines the provider configuration.
func (p *K3dProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages k3d clusters and the workloads that run on them.",
		Attributes: map[string]schema.Attribute{
			"docker_host": schema.StringAttribute{
				MarkdownDescription: "Docker endpoint, using `unix://`, `tcp://`, or `ssh://`. " +
					"Falls back to the `DOCKER_HOST` environment variable, then the Docker client default.",
				Optional: true,
				Validators: []validator.String{
					stringvalidator.RegexMatches(dockerHostPattern, "must start with unix://, tcp://, or ssh:// and include an address"),
				},
			},
			"kubeconfig": schema.StringAttribute{
				MarkdownDescription: "Kubeconfig contents, not a path, for resources and data sources that set neither `cluster` nor `kubeconfig`. " +
					"They then need no Docker access, so this is the way to manage and import objects in a cluster on another machine. " +
					"Falls back to the `K3D_KUBECONFIG` environment variable. " +
					"It is not stored in Terraform state, and it accepts an ephemeral variable. " +
					"Pointing it at a different cluster makes Terraform plan to create every object there.",
				Optional:  true,
				Sensitive: true,
			},
		},
	}
}

// Configure points the k3d library at the configured Docker endpoint. k3d reads
// DOCKER_HOST from the process environment on every call, so this is the only
// way to select it, and it applies to this whole provider process. The kubeconfig
// is passed to resources and data sources instead, and can be unknown while
// planning, because planning a new object connects to nothing.
func (p *K3dProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var data providerModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if data.DockerHost.IsUnknown() {
		resp.Diagnostics.AddAttributeError(
			path.Root("docker_host"),
			"Unknown Docker host",
			"docker_host cannot come from a resource created in the same apply, because data sources need the Docker endpoint during refresh.",
		)
		return
	}

	kubeconfig := data.Kubeconfig
	if env := os.Getenv(kubeconfigEnv); kubeconfig.IsNull() && env != "" {
		kubeconfig = types.StringValue(env)
	}
	if !kubeconfig.IsNull() && !kubeconfig.IsUnknown() {
		if _, err := kube.CurrentContext(kubeconfig.ValueString()); err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("kubeconfig"), "Invalid kubeconfig",
				fmt.Sprintf("The provider's kubeconfig, or %s, cannot be used: %s", kubeconfigEnv, err))
			return
		}
	}
	resp.ResourceData = kubeconfig
	resp.DataSourceData = kubeconfig

	if data.DockerHost.IsNull() {
		return
	}

	if err := os.Setenv(dockerHostEnv, data.DockerHost.ValueString()); err != nil {
		resp.Diagnostics.AddError("Failed to set Docker host", fmt.Sprintf("set %s: %s", dockerHostEnv, err))
	}
}

// Resources returns the resources the provider supports.
func (p *K3dProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewClusterResource,
		NewRegistryResource,
		NewNamespaceResource,
		NewConfigMapResource,
		NewSecretResource,
		NewJobResource,
		NewManifestResource,
		NewImageResource,
		NewHelmReleaseResource,
		NewIstioResource,
		NewArgoApplicationResource,
	}
}

// DataSources returns the data sources the provider supports.
func (p *K3dProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewClusterDataSource,
		NewRegistryDataSource,
		NewContextDataSource,
		NewNamespaceDataSource,
		NewConfigMapDataSource,
		NewSecretDataSource,
	}
}
