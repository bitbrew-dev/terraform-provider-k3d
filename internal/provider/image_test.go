package provider

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestApplySourceKeepsUnknowns(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	known := func() imageModel {
		return imageModel{
			Cluster:    types.StringValue("demo"),
			Name:       types.StringValue("app"),
			SrcPath:    types.StringValue(dir),
			Dockerfile: types.StringValue("Dockerfile"),
			BuildArgs:  types.MapNull(types.StringType),
		}
	}

	tests := []struct {
		name                     string
		edit                     func(*imageModel)
		idKnown, tagKnown, image bool
	}{
		{"all known", func(*imageModel) {}, true, true, true},
		{"unknown cluster", func(m *imageModel) { m.Cluster = types.StringUnknown() }, false, true, true},
		{"unknown name", func(m *imageModel) { m.Name = types.StringUnknown() }, false, true, false},
		{"unknown folder", func(m *imageModel) { m.SrcPath = types.StringUnknown() }, true, false, false},
		{"unknown build argument", func(m *imageModel) {
			m.BuildArgs = types.MapValueMust(types.StringType, map[string]attr.Value{"A": types.StringUnknown()})
		}, true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := known()
			tt.edit(&data)
			if diags := applySource(context.Background(), &data); diags.HasError() {
				t.Fatal(diags)
			}
			if got := !data.ID.IsUnknown(); got != tt.idKnown {
				t.Errorf("id known = %t, want %t", got, tt.idKnown)
			}
			if got := !data.Tag.IsUnknown(); got != tt.tagKnown {
				t.Errorf("tag known = %t, want %t", got, tt.tagKnown)
			}
			if got := !data.Image.IsUnknown(); got != tt.image {
				t.Errorf("image known = %t, want %t", got, tt.image)
			}
		})
	}
}
