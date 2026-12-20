package provider

import (
	"maps"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// testKubeconfig returns a kubeconfig that parses and reaches nothing.
func testKubeconfig(name string) string {
	return `apiVersion: v1
kind: Config
current-context: ` + name + `
contexts: [{name: ` + name + `, context: {cluster: ` + name + `, user: ` + name + `}}]
clusters: [{name: ` + name + `, cluster: {server: "https://127.0.0.1:1"}}]
users: [{name: ` + name + `, user: {token: ` + name + `}}]
`
}

func TestResolveKubeconfig(t *testing.T) {
	own, fromProvider := testKubeconfig("own"), testKubeconfig("provider")

	tests := []struct {
		name       string
		kubeconfig types.String
		provider   types.String
		want       string
		wantErr    string
	}{
		{name: "own wins", kubeconfig: types.StringValue(own), provider: types.StringValue(fromProvider), want: own},
		{name: "own needs no provider value", kubeconfig: types.StringValue(own), want: own},
		{name: "own wins over an unknown provider value", kubeconfig: types.StringValue(own), provider: types.StringUnknown(), want: own},
		{name: "provider is the fallback", provider: types.StringValue(fromProvider), want: fromProvider},
		{name: "unknown provider value", provider: types.StringUnknown(), wantErr: "not known yet"},
		{name: "nothing set", wantErr: "set cluster or kubeconfig here, or kubeconfig on the provider"},
		{name: "empty own does not fall back", kubeconfig: types.StringValue(""), provider: types.StringValue(fromProvider), wantErr: "kubeconfig is empty"},
		{name: "a path", kubeconfig: types.StringValue("/home/me/.kube/config"), wantErr: "not its path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := connection{configured: true, providerKubeconfig: tt.provider}
			got, err := c.resolveKubeconfig(t.Context(), types.StringNull(), tt.kubeconfig)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				if isGone(err) {
					t.Error("a missing connection must not look like a deleted object")
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("got %q (%v), want %q", got, err, tt.want)
			}
		})
	}

	t.Run("cluster wins", func(t *testing.T) {
		t.Setenv(dockerHostEnv, "tcp://127.0.0.1:1")
		c := connection{configured: true, providerKubeconfig: types.StringValue(fromProvider)}
		if got, err := c.resolveKubeconfig(t.Context(), types.StringValue("c"), types.StringNull()); err == nil {
			t.Errorf("got %q, want the error from looking the cluster up in Docker", got)
		}
	})
}

// testServer serves the same provider instance every time, like the acceptance
// tests do.
func testServer(t *testing.T) tfprotov6.ProviderServer {
	t.Helper()
	server, err := testAccFactories[typeName]()
	if err != nil {
		t.Fatal(err)
	}
	return server
}

// testDynamic builds a value of a schema's type, with every other attribute null.
func testDynamic(t *testing.T, schema *tfprotov6.Schema, values map[string]any) *tfprotov6.DynamicValue {
	t.Helper()
	objectType := schema.ValueType().(tftypes.Object)
	attributes := make(map[string]tftypes.Value, len(objectType.AttributeTypes))
	for name, attributeType := range objectType.AttributeTypes {
		attributes[name] = tftypes.NewValue(attributeType, values[name])
	}
	value, err := tfprotov6.NewDynamicValue(objectType, tftypes.NewValue(objectType, attributes))
	if err != nil {
		t.Fatal(err)
	}
	return &value
}

func testSchemas(t *testing.T, server tfprotov6.ProviderServer) *tfprotov6.GetProviderSchemaResponse {
	t.Helper()
	schemas, err := server.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	return schemas
}

func testConfigureServer(t *testing.T, server tfprotov6.ProviderServer, kubeconfig any) {
	t.Helper()
	resp, err := server.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{
		Config: testDynamic(t, testSchemas(t, server).Provider, map[string]any{"kubeconfig": kubeconfig}),
	})
	if err != nil || len(resp.Diagnostics) > 0 {
		t.Fatalf("configure: %v %v", err, resp.Diagnostics)
	}
}

// TestConnectionRequired covers each provider configuration in turn on one
// provider instance, so a value kept from an earlier one would show.
func TestConnectionRequired(t *testing.T) {
	t.Setenv(kubeconfigEnv, "")
	namespace := func(extra map[string]any) map[string]any {
		values := map[string]any{"name": "a"}
		maps.Copy(values, extra)
		return values
	}
	validate := func(t *testing.T, server tfprotov6.ProviderServer, values map[string]any) (resourceErrors, dataErrors int) {
		t.Helper()
		schemas := testSchemas(t, server)
		res, err := server.ValidateResourceConfig(t.Context(), &tfprotov6.ValidateResourceConfigRequest{
			TypeName: "k3d_namespace", Config: testDynamic(t, schemas.ResourceSchemas["k3d_namespace"], values),
		})
		if err != nil {
			t.Fatal(err)
		}
		data, err := server.ValidateDataResourceConfig(t.Context(), &tfprotov6.ValidateDataResourceConfigRequest{
			TypeName: "k3d_namespace", Config: testDynamic(t, schemas.DataSourceSchemas["k3d_namespace"], values),
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(res.Diagnostics), len(data.Diagnostics)
	}

	tests := []struct {
		name       string
		configure  bool
		kubeconfig any
		values     map[string]any
		want       int
	}{
		{name: "provider value", configure: true, kubeconfig: testKubeconfig("a"), values: namespace(nil)},
		{name: "nothing, after a configuration that had one", configure: true, values: namespace(nil), want: 1},
		{name: "unknown provider value", configure: true, kubeconfig: tftypes.UnknownValue, values: namespace(nil)},
		{name: "unknown cluster", configure: true, values: namespace(map[string]any{"cluster": tftypes.UnknownValue})},
		{name: "own cluster", configure: true, values: namespace(map[string]any{"cluster": "c"})},
		{name: "both", configure: true, values: namespace(map[string]any{"cluster": "c", "kubeconfig": "k"}), want: 1},
		{name: "provider not configured yet", values: namespace(nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := testServer(t)
			if tt.configure {
				testConfigureServer(t, server, tt.kubeconfig)
			}
			resourceErrors, dataErrors := validate(t, server, tt.values)
			if resourceErrors != tt.want || dataErrors != tt.want {
				t.Errorf("got %d resource and %d data source errors, want %d", resourceErrors, dataErrors, tt.want)
			}
		})
	}
}
