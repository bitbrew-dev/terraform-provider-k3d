package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestImportWithoutCluster(t *testing.T) {
	tests := map[string]struct {
		id        string
		namespace string
		name      string
	}{
		"k3d_namespace":          {id: "/app", name: "app"},
		"k3d_config_map":         {id: "/app/aquor", namespace: "app", name: "aquor"},
		"k3d_secret":             {id: "/app/aquor", namespace: "app", name: "aquor"},
		"k3d_job":                {id: "/app/aquor", namespace: "app", name: "aquor"},
		"k3d_helm_release":       {id: "/app/aquor", namespace: "app", name: "aquor"},
		"k3d_argocd_application": {id: "/argocd/aquor", namespace: "argocd", name: "aquor"},
		"k3d_istio":              {id: "/istio-system", namespace: "istio-system"},
		"k3d_manifest":           {id: "|v1|ConfigMap|app|aquor", namespace: "app", name: "aquor"},
	}
	for typeName, tt := range tests {
		for _, cluster := range []string{"", "demo"} {
			t.Run(typeName+" "+cluster, func(t *testing.T) {
				got := testImport(t, typeName, cluster+tt.id)
				want := map[string]string{"cluster": cluster, "kubeconfig": "", "namespace": tt.namespace, "name": tt.name}
				for attribute, value := range want {
					live, ok := got[attribute]
					if !ok {
						continue
					}
					if live.IsNull() != (value == "") {
						t.Errorf("%s null = %v, want %q", attribute, live.IsNull(), value)
						continue
					}
					var text string
					if value != "" && (live.As(&text) != nil || text != value) {
						t.Errorf("%s = %q, want %q", attribute, text, value)
					}
				}
			})
		}
	}
}

func testImport(t *testing.T, typeName, id string) map[string]tftypes.Value {
	t.Helper()
	server := testServer(t)
	objectType := testSchemas(t, server).ResourceSchemas[typeName].ValueType()
	resp, err := server.ImportResourceState(t.Context(), &tfprotov6.ImportResourceStateRequest{TypeName: typeName, ID: id})
	if err != nil || len(resp.Diagnostics) > 0 {
		t.Fatalf("import: %v %v", err, resp.Diagnostics)
	}
	state, err := resp.ImportedResources[0].State.Unmarshal(objectType)
	if err != nil {
		t.Fatal(err)
	}
	attributes := map[string]tftypes.Value{}
	if err := state.As(&attributes); err != nil {
		t.Fatal(err)
	}
	return attributes
}
