package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/bitbrew-dev/terraform-provider-k3d/internal/k3dclient"
	"github.com/bitbrew-dev/terraform-provider-k3d/internal/kube"
	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	// errClusterGone reports that a resource's cluster no longer exists, so the
	// object is gone with it. An unreachable Docker or API is a different error.
	errClusterGone = errors.New("cluster not found")

	errNoConnection = errors.New("no cluster to connect to: set cluster or kubeconfig here, " +
		"or kubeconfig on the provider, which falls back to the " + kubeconfigEnv + " environment variable")

	errUnknownKubeconfig = errors.New("the kubeconfig is not known yet, because it comes from something that has not been applied: " +
		"apply that first, or use a kubeconfig that is already known")
)

// connection resolves which cluster an object is in. The framework hands the
// provider's kubeconfig to each new resource and data source, so it lives only as
// long as the provider configuration it came from.
type connection struct {
	configured         bool
	providerKubeconfig types.String
}

// setProviderData keeps the provider's kubeconfig. Data is nil when Terraform
// validates before configuring the provider.
func (c *connection) setProviderData(data any) {
	c.providerKubeconfig, c.configured = data.(types.String)
}

// connect returns a client for a resource. It runs only at apply and refresh,
// never while planning a new object, so an object can share an apply with the
// cluster it lives in.
func (c connection) connect(ctx context.Context, cluster, kubeconfig types.String) (*kube.Client, error) {
	raw, err := c.resolveKubeconfig(ctx, cluster, kubeconfig)
	if err != nil {
		return nil, err
	}
	return kube.New(raw)
}

// resolveKubeconfig uses the object's cluster, then its kubeconfig, then the
// provider's kubeconfig.
func (c connection) resolveKubeconfig(ctx context.Context, cluster, kubeconfig types.String) (string, error) {
	if !cluster.IsNull() {
		raw, err := k3dclient.GetKubeconfig(ctx, cluster.ValueString())
		if errors.Is(err, k3dclient.ErrNotFound) {
			return "", fmt.Errorf("%w: %s", errClusterGone, cluster.ValueString())
		}
		return raw, err
	}

	if kubeconfig.IsNull() {
		kubeconfig = c.providerKubeconfig
	}
	if kubeconfig.IsNull() {
		return "", errNoConnection
	}
	if kubeconfig.IsUnknown() {
		return "", errUnknownKubeconfig
	}
	raw := kubeconfig.ValueString()
	if _, err := kube.CurrentContext(raw); err != nil {
		return "", err
	}
	return raw, nil
}

// connectionRequired fails the plan when nothing says which cluster to use. The
// provider's kubeconfig is not available to terraform validate, so it passes there.
type connectionRequired struct{ connection }

// Description returns a plain text description of the check.
func (v connectionRequired) Description(context.Context) string {
	return "cluster or kubeconfig must be set, here or on the provider"
}

// MarkdownDescription returns a markdown description of the check.
func (v connectionRequired) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

// ValidateResource runs the check on a resource.
func (v connectionRequired) ValidateResource(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	resp.Diagnostics.Append(v.check(ctx, req.Config)...)
}

// ValidateDataSource runs the check on a data source.
func (v connectionRequired) ValidateDataSource(ctx context.Context, req datasource.ValidateConfigRequest, resp *datasource.ValidateConfigResponse) {
	resp.Diagnostics.Append(v.check(ctx, req.Config)...)
}

func (v connectionRequired) check(ctx context.Context, config tfsdk.Config) diag.Diagnostics {
	var cluster, kubeconfig types.String
	diags := config.GetAttribute(ctx, path.Root("cluster"), &cluster)
	diags.Append(config.GetAttribute(ctx, path.Root("kubeconfig"), &kubeconfig)...)
	if !diags.HasError() && v.configured && cluster.IsNull() && kubeconfig.IsNull() && v.providerKubeconfig.IsNull() {
		diags.AddError("Missing connection", errNoConnection.Error())
	}
	return diags
}

// resourceConnection is embedded by resources that live in a cluster.
type resourceConnection struct{ connection }

// Configure receives the provider's kubeconfig.
func (c *resourceConnection) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	c.setProviderData(req.ProviderData)
}

func (c *resourceConnection) connectionValidators() []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.Conflicting(path.MatchRoot("cluster"), path.MatchRoot("kubeconfig")),
		connectionRequired{c.connection},
	}
}

// dataSourceConnection is embedded by data sources that read from a cluster.
type dataSourceConnection struct{ connection }

// Configure receives the provider's kubeconfig.
func (c *dataSourceConnection) Configure(_ context.Context, req datasource.ConfigureRequest, _ *datasource.ConfigureResponse) {
	c.setProviderData(req.ProviderData)
}

func (c *dataSourceConnection) connectionValidators() []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.Conflicting(path.MatchRoot("cluster"), path.MatchRoot("kubeconfig")),
		connectionRequired{c.connection},
	}
}
