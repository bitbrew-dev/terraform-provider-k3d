package provider

import (
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const testReleaseType = "k3d_helm_release"

// testRelease builds the arguments of a release with every default filled in.
func testRelease(srcPath string, extra map[string]any) map[string]any {
	values := map[string]any{
		"name": "demo", "namespace": "default", "src_path": srcPath,
		"plain_http": false, "create_namespace": false, "take_ownership": false,
		"wait": true, "wait_for_jobs": false, "atomic": false, "cleanup_on_fail": false,
		"max_history": int64(defaultMaxHistory), "timeout": defaultReleaseTimeout,
	}
	maps.Copy(values, extra)
	return values
}

// testReleaseState adds what Terraform refreshed from the cluster: revision 3,
// while Terraform last applied revision 1.
func testReleaseState(arguments map[string]any, status string) map[string]any {
	values := maps.Clone(arguments)
	maps.Copy(values, map[string]any{
		"id": "/default/demo", "chart_digest": "installed", "revision": int64(3), "status": status,
		"deployed_chart_version": "1.1.0", "app_version": "2.1",
	})
	return values
}

type testReleasePlan struct {
	*tfprotov6.PlanResourceChangeResponse
	values map[string]tftypes.Value
	noop   bool
}

// testPlanRelease plans like Terraform does: the proposed state is the
// configuration, plus the prior values of the read-only attributes.
func testPlanRelease(t *testing.T, server tfprotov6.ProviderServer, prior, config map[string]any) testReleasePlan {
	t.Helper()
	schema := testSchemas(t, server).ResourceSchemas[testReleaseType]
	objectType := schema.ValueType()

	proposed := maps.Clone(config)
	for _, name := range []string{"id", "chart_digest", "revision", "status", "deployed_chart_version", "app_version"} {
		proposed[name] = prior[name]
	}
	priorState := testDynamic(t, schema, prior)
	if prior == nil {
		null, err := tfprotov6.NewDynamicValue(objectType, tftypes.NewValue(objectType, nil))
		if err != nil {
			t.Fatal(err)
		}
		priorState = &null
	}
	resp, err := server.PlanResourceChange(t.Context(), &tfprotov6.PlanResourceChangeRequest{
		TypeName:         testReleaseType,
		PriorState:       priorState,
		ProposedNewState: testDynamic(t, schema, proposed),
		Config:           testDynamic(t, schema, config),
		PriorPrivate:     []byte(`{"applied_revision":"MQ=="}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	plan := testReleasePlan{PlanResourceChangeResponse: resp}
	if resp.PlannedState == nil {
		return plan
	}
	planned, err := resp.PlannedState.Unmarshal(objectType)
	if err != nil {
		t.Fatal(err)
	}
	before, err := priorState.Unmarshal(objectType)
	if err != nil {
		t.Fatal(err)
	}
	if err := planned.As(&plan.values); err != nil {
		t.Fatal(err)
	}
	plan.noop = planned.Equal(before)
	return plan
}

func TestInstallOnceNeverPlansAnUpgrade(t *testing.T) {
	server := testServer(t)
	chart := writeTestChart(t)
	missing := filepath.Join(chart, "missing")
	once := map[string]any{"install_once": true}

	for _, status := range []string{"deployed", "failed", "pending-upgrade", "pending-rollback"} {
		t.Run("upgraded outside and "+status, func(t *testing.T) {
			arguments := testRelease(chart, once)
			plan := testPlanRelease(t, server, testReleaseState(arguments, status), arguments)
			if len(plan.Diagnostics) > 0 || !plan.noop {
				t.Errorf("planned a change (%v): %v", plan.Diagnostics, plan.values)
			}
		})
	}

	t.Run("missing chart and wrong digest", func(t *testing.T) {
		arguments := testRelease(missing, map[string]any{"install_once": true, "expected_chart_digest": "wrong"})
		plan := testPlanRelease(t, server, testReleaseState(arguments, "deployed"), arguments)
		if len(plan.Diagnostics) > 0 || !plan.noop {
			t.Errorf("planned a change (%v): %v", plan.Diagnostics, plan.values)
		}
	})

	imported := map[string]any{
		"id": "/default/demo", "name": "demo", "namespace": "default",
		"revision": int64(3), "status": "failed", "deployed_chart_version": "1.1.0", "app_version": "2.1",
	}
	updates := []struct {
		name   string
		prior  map[string]any
		config map[string]any
	}{
		{"changed arguments", testReleaseState(testRelease(chart, once), "failed"), testRelease(missing, map[string]any{"install_once": true, "timeout": "1m"})},
		{"unknown argument", testReleaseState(testRelease(chart, once), "deployed"), testRelease(chart, map[string]any{"install_once": true, "src_path": tftypes.UnknownValue})},
		{"turned on", testReleaseState(testRelease(chart, nil), "deployed"), testRelease(missing, once)},
		{"imported", imported, testRelease(missing, once)},
	}
	for _, tt := range updates {
		t.Run(tt.name, func(t *testing.T) {
			plan := testPlanRelease(t, server, tt.prior, tt.config)
			if len(plan.Diagnostics) > 0 || len(plan.RequiresReplace) > 0 || plan.noop {
				t.Fatalf("want an in-place update: noop %v, replace %v, %v", plan.noop, plan.RequiresReplace, plan.Diagnostics)
			}
			schema := testSchemas(t, server).ResourceSchemas[testReleaseType]
			before, err := testDynamic(t, schema, tt.prior).Unmarshal(schema.ValueType())
			if err != nil {
				t.Fatal(err)
			}
			prior := map[string]tftypes.Value{}
			if err := before.As(&prior); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"id", "chart_digest", "revision", "status", "deployed_chart_version", "app_version"} {
				if !plan.values[name].Equal(prior[name]) {
					t.Errorf("%s = %v, want %v", name, plan.values[name], prior[name])
				}
			}
		})
	}
}

// TestInstallOnceRecordsWithoutACluster applies a change with no connection at
// all, so reaching for the cluster would fail.
func TestInstallOnceRecordsWithoutACluster(t *testing.T) {
	server := testServer(t)
	schema := testSchemas(t, server).ResourceSchemas[testReleaseType]
	prior := testReleaseState(testRelease("/old", map[string]any{"install_once": true}), "failed")
	config := testRelease("/new", map[string]any{"install_once": true})
	plan := testPlanRelease(t, server, prior, config)

	resp, err := server.ApplyResourceChange(t.Context(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName:       testReleaseType,
		PriorState:     testDynamic(t, schema, prior),
		PlannedState:   plan.PlannedState,
		Config:         testDynamic(t, schema, config),
		PlannedPrivate: plan.PlannedPrivate,
	})
	if err != nil || len(resp.Diagnostics) > 0 {
		t.Fatalf("apply: %v %v", err, resp.Diagnostics)
	}
	got, err := resp.NewState.Unmarshal(schema.ValueType())
	if err != nil {
		t.Fatal(err)
	}
	want, err := testDynamic(t, schema, testReleaseState(config, "failed")).Unmarshal(schema.ValueType())
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(want) {
		t.Errorf("state = %v, want %v", got, want)
	}
}

func TestInstallOnceStillChecksAnInstall(t *testing.T) {
	server := testServer(t)
	chart := writeTestChart(t)
	tests := []struct {
		name    string
		config  map[string]any
		wantErr string
	}{
		{"missing chart", testRelease(filepath.Join(chart, "missing"), map[string]any{"install_once": true}), "Invalid chart"},
		{"wrong digest", testRelease(chart, map[string]any{"install_once": true, "expected_chart_digest": "wrong"}), "Chart digest mismatch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := testPlanRelease(t, server, nil, tt.config)
			if len(plan.Diagnostics) != 1 || plan.Diagnostics[0].Summary != tt.wantErr {
				t.Errorf("diagnostics = %v, want %q", plan.Diagnostics, tt.wantErr)
			}
		})
	}
}

func TestInstallOnceKeepsReplacement(t *testing.T) {
	server := testServer(t)
	chart := writeTestChart(t)
	prior := testReleaseState(testRelease(chart, map[string]any{"install_once": true}), "deployed")
	for name, value := range map[string]any{"name": "other", "namespace": "other", "cluster": "other"} {
		plan := testPlanRelease(t, server, prior, testRelease(chart, map[string]any{"install_once": true, name: value}))
		if len(plan.RequiresReplace) != 1 || !strings.Contains(plan.RequiresReplace[0].String(), name) {
			t.Errorf("changed %s: replace = %v, %v", name, plan.RequiresReplace, plan.Diagnostics)
		}
	}
}

func TestInstallOnceOffPlansTheUpgrade(t *testing.T) {
	server := testServer(t)
	chart := writeTestChart(t)
	prior := testReleaseState(testRelease(chart, map[string]any{"install_once": true}), "deployed")
	for name, off := range map[string]any{"removed": nil, "false": false} {
		t.Run(name, func(t *testing.T) {
			plan := testPlanRelease(t, server, prior, testRelease(chart, map[string]any{"install_once": off}))
			if len(plan.Diagnostics) > 0 || plan.values["revision"].IsKnown() || plan.values["status"].IsKnown() {
				t.Errorf("want an upgrade (%v): %v", plan.Diagnostics, plan.values)
			}
		})
	}
}

// TestInstallOnceUnknown refuses to plan an installed release without knowing
// whether apply would upgrade it.
func TestInstallOnceUnknown(t *testing.T) {
	server := testServer(t)
	chart := writeTestChart(t)
	config := testRelease(chart, map[string]any{"install_once": tftypes.UnknownValue})

	if plan := testPlanRelease(t, server, nil, config); len(plan.Diagnostics) > 0 {
		t.Errorf("new release: %v", plan.Diagnostics)
	}
	prior := testReleaseState(testRelease(chart, map[string]any{"install_once": true}), "deployed")
	plan := testPlanRelease(t, server, prior, config)
	if len(plan.Diagnostics) != 1 || plan.Diagnostics[0].Summary != "Unknown install_once" {
		t.Errorf("installed release: diagnostics = %v", plan.Diagnostics)
	}
}

// TestReleaseStateWithoutInstallOnce reads state as v1.2.0 wrote it, before
// install_once existed.
func TestReleaseStateWithoutInstallOnce(t *testing.T) {
	server := testServer(t)
	chart := writeTestChart(t)
	schema := testSchemas(t, server).ResourceSchemas[testReleaseType]
	upgraded, err := server.UpgradeResourceState(t.Context(), &tfprotov6.UpgradeResourceStateRequest{
		TypeName: testReleaseType,
		RawState: &tfprotov6.RawState{JSON: []byte(`{"name":"demo"}`)},
	})
	if err != nil || len(upgraded.Diagnostics) > 0 {
		t.Fatalf("upgrade state: %v %v", err, upgraded.Diagnostics)
	}
	if _, err := upgraded.UpgradedState.Unmarshal(schema.ValueType()); err != nil {
		t.Fatal(err)
	}

	digest, diags := planChartDigest(helmReleaseModel{SrcPath: types.StringValue(chart), ExpectedChartDigest: types.StringNull()})
	if diags.HasError() {
		t.Fatal(diags)
	}
	arguments := testRelease(chart, nil)
	prior := testReleaseState(arguments, "deployed")
	prior["chart_digest"] = digest.ValueString()
	prior["revision"] = int64(1)
	if plan := testPlanRelease(t, server, prior, arguments); len(plan.Diagnostics) > 0 || !plan.noop {
		t.Errorf("planned a change (%v): %v", plan.Diagnostics, plan.values)
	}
}
