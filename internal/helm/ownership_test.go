package helm

import (
	"encoding/json"
	"testing"

	"helm.sh/helm/v4/pkg/kube"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestFieldManagerDoesNotDependOnTheBinary(t *testing.T) {
	if kube.ManagedFieldsManager != "helm" {
		t.Errorf("field manager = %q, want the Helm CLI's", kube.ManagedFieldsManager)
	}
}

func TestOwnershipPatch(t *testing.T) {
	entry := func(manager string, operation metav1.ManagedFieldsOperationType, fields string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{
			Manager: manager, Operation: operation, APIVersion: "v1", FieldsType: "FieldsV1",
			FieldsV1: metav1.NewFieldsV1(`{"f:data":{` + fields + `}}`),
		}
	}
	const apply, update = metav1.ManagedFieldsOperationApply, metav1.ManagedFieldsOperationUpdate

	tests := []struct {
		name    string
		entries []metav1.ManagedFieldsEntry
		want    map[string]string
	}{
		{name: "nothing owned"},
		{name: "already helm", entries: []metav1.ManagedFieldsEntry{entry("helm", apply, `"f:a":{}`)}},
		{
			name: "others are left alone",
			entries: []metav1.ManagedFieldsEntry{
				entry("terraform-provider-k3d", apply, `"f:a":{}`),
				entry("argocd-controller", apply, `"f:b":{}`),
				entry("terraform-provider-k3d_v1.1.0", update, `"f:c":{}`),
			},
		},
		{
			name:    "one old version",
			entries: []metav1.ManagedFieldsEntry{entry("terraform-provider-k3d_v1.1.0", apply, `"f:a":{}`), entry("other", apply, `"f:b":{}`)},
			want:    map[string]string{"helm": `{"f:data":{"f:a":{}}}`, "other": `{"f:data":{"f:b":{}}}`},
		},
		{
			name: "several old versions merge into helm",
			entries: []metav1.ManagedFieldsEntry{
				entry("helm", apply, `"f:a":{}`),
				entry("terraform-provider-k3d_v1.0.0", apply, `"f:b":{}`),
				entry("terraform-provider-k3d_v1.1.0.exe", apply, `"f:c":{}`),
			},
			want: map[string]string{"helm": `{"f:data":{"f:a":{},"f:b":{},"f:c":{}}}`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}}
			obj.SetName("a")
			obj.SetResourceVersion("7")
			obj.SetManagedFields(tt.entries)

			patch, err := ownershipPatch(obj)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == nil {
				if len(patch) > 0 {
					t.Errorf("got %s, want no patch", patch)
				}
				return
			}

			var operations []struct {
				Path  string
				Value json.RawMessage
			}
			if err := json.Unmarshal(patch, &operations); err != nil {
				t.Fatal(err)
			}
			if len(operations) != 2 || operations[1].Path != "/metadata/resourceVersion" || string(operations[1].Value) != `"7"` {
				t.Fatalf("got %s, want the fields and the version they were read at", patch)
			}
			var got []metav1.ManagedFieldsEntry
			if err := json.Unmarshal(operations[0].Value, &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Errorf("got %d managers, want %d: %s", len(got), len(tt.want), patch)
			}
			for _, e := range got {
				if e.Operation != apply || e.FieldsV1.GetRawString() != tt.want[e.Manager] {
					t.Errorf("%s %s owns %s, want %s", e.Manager, e.Operation, e.FieldsV1.GetRawString(), tt.want[e.Manager])
				}
			}
		})
	}
}
