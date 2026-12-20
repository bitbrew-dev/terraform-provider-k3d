package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/bitbrew-dev/terraform-provider-k3d/internal/helm"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

const (
	testReleaseAddress = "k3d_helm_release.test"
	testBadImage       = "tfacc.invalid/missing:1"
)

// testAccHookChart writes a chart whose hooks each leave a Job named after the
// revision that ran it, so a hook that ran is always visible.
func testAccHookChart(t *testing.T, version string) string {
	t.Helper()
	dir := testAccChart(t)
	testAccWriteFile(t, dir, "Chart.yaml", "apiVersion: v2\nname: demo\nversion: "+version+"\nappVersion: \"2.0\"\n")
	testAccWriteFile(t, dir, "templates/hook.yaml", `
{{- range $hook := list "post-install" "pre-upgrade" }}
---
apiVersion: batch/v1
kind: Job
metadata:
  name: {{ $.Release.Name }}-{{ $hook }}-{{ $.Release.Revision }}
  labels:
    hook-of: {{ $.Release.Name }}
  annotations:
    helm.sh/hook: {{ $hook }}
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: main
          image: {{ $.Values.image }}
          command: ["true"]
{{- end }}
`)
	return dir
}

// testAccUpgradeOutside upgrades a release the way a CLI would.
func testAccUpgradeOutside(t *testing.T, cluster, chartPath, name string, values map[string]any, timeout time.Duration) error {
	t.Helper()
	ch, err := helm.Source{Path: chartPath}.Load()
	if err != nil {
		t.Fatal(err)
	}
	options := helm.Options{Name: name, Namespace: "default", Wait: true, Timeout: timeout}
	_, err = testAccHelmClient(t, cluster).Upgrade(context.Background(), ch, values, options)
	return err
}

// testAccLiveRelease compares every revision Helm stored, every hook that ran,
// and the deployed values with what is expected.
func testAccLiveRelease(t *testing.T, cluster, name, revisions, hooks, message string) resource.TestCheckFunc {
	return resource.ComposeAggregateTestCheckFunc(
		testAccExpectKubectl(t, cluster, revisions, "get", "secret", "-n", "default", "-l", "owner=helm,name="+name, "-o", "jsonpath={.items[*].metadata.labels.version}"),
		testAccExpectKubectl(t, cluster, hooks, "get", "job", "-n", "default", "-l", "hook-of="+name, "-o", "jsonpath={.items[*].metadata.name}"),
		testAccMessage(t, cluster, name, message),
	)
}

// expectRecordOnly expects an in-place update that shows the live revision and
// status as known values.
func expectRecordOnly(revision int64, status string) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
		plancheck.ExpectResourceAction(testReleaseAddress, plancheck.ResourceActionUpdate),
		plancheck.ExpectKnownValue(testReleaseAddress, tfjsonpath.New("revision"), knownvalue.Int64Exact(revision)),
		plancheck.ExpectKnownValue(testReleaseAddress, tfjsonpath.New("status"), knownvalue.StringExact(status)),
	}}
}

func expectEmptyPlan() resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}
}

func TestAccHelmRelease_installOnceNeverUpgrades(t *testing.T) {
	cluster := testAccSharedCluster(t)
	name := testAccObjectName()
	chartPath := testAccHookChart(t, "1.0.0")
	newer := testAccHookChart(t, "1.1.0")
	installHook := name + "-post-install-1"

	config := func(src, message, extra string) string {
		return testAccLocalRelease(cluster, name, src, fmt.Sprintf("values = [yamlencode({ message = %q })]\n%s", message, extra))
	}
	const once = "install_once = true"
	installed := config(chartPath, "terraform", once)

	resource.Test(t, testAccCaseFor(
		resource.TestStep{
			Config:      config(chartPath, "terraform", once+"\nexpected_chart_digest = \"wrong\""),
			ExpectError: regexp.MustCompile(`Chart digest mismatch`),
		},
		resource.TestStep{
			Config: installed,
			Check:  testAccLiveRelease(t, cluster, name, "1", installHook, "terraform"),
		},
		resource.TestStep{
			PreConfig: func() {
				if err := testAccUpgradeOutside(t, cluster, newer, name, map[string]any{"message": "cli"}, 4*time.Minute); err != nil {
					t.Fatal(err)
				}
				testAccWriteFile(t, chartPath, "values.yaml", "message: edited\nimage: "+testJobImage+"\n")
			},
			Config:           installed,
			ConfigPlanChecks: expectEmptyPlan(),
			Check: resource.ComposeAggregateTestCheckFunc(
				testAccLiveRelease(t, cluster, name, "1 2", installHook+" "+name+"-pre-upgrade-2", "cli"),
				resource.TestCheckResourceAttr(testReleaseAddress, "revision", "2"),
				resource.TestCheckResourceAttr(testReleaseAddress, "deployed_chart_version", "1.1.0"),
			),
		},
		resource.TestStep{
			PreConfig: func() {
				testAccWriteFile(t, newer, "templates/broken.yaml", "apiVersion: v1\nkind: Pod\nmetadata:\n  name: {{ .Release.Name }}-broken\nspec:\n  containers:\n    - name: main\n      image: "+testBadImage+"\n")
				if err := testAccUpgradeOutside(t, cluster, newer, name, map[string]any{"message": "broken"}, 20*time.Second); err == nil {
					t.Fatal("the upgrade should have failed")
				}
				if err := os.RemoveAll(chartPath); err != nil {
					t.Fatal(err)
				}
			},
			Config:           installed,
			ConfigPlanChecks: expectEmptyPlan(),
			Check: resource.ComposeAggregateTestCheckFunc(
				testAccLiveRelease(t, cluster, name, "1 2 3", installHook+" "+name+"-pre-upgrade-2 "+name+"-pre-upgrade-3", "broken"),
				resource.TestCheckResourceAttr(testReleaseAddress, "status", "failed"),
			),
		},
		resource.TestStep{
			Config:           config(filepath.Join(chartPath, "other"), "changed", once+"\nexpected_chart_digest = \"wrong\"\nmax_history = 3"),
			ConfigPlanChecks: expectRecordOnly(3, "failed"),
			Check: resource.ComposeAggregateTestCheckFunc(
				testAccLiveRelease(t, cluster, name, "1 2 3", installHook+" "+name+"-pre-upgrade-2 "+name+"-pre-upgrade-3", "broken"),
				resource.TestCheckResourceAttr(testReleaseAddress, "max_history", "3"),
			),
		},
	))

	if _, err := testAccHelmClient(t, cluster).Get(name); err == nil {
		t.Error("the release still exists after destroy")
	}
}

func TestAccHelmRelease_installOnceSwitch(t *testing.T) {
	cluster := testAccSharedCluster(t)
	name := testAccObjectName()
	chartPath := testAccHookChart(t, "1.0.0")
	hooks := name + "-post-install-1 " + name + "-pre-upgrade-2"

	config := func(extra string) string {
		return testAccLocalRelease(cluster, name, chartPath, "values = [yamlencode({ message = \"terraform\" })]\n"+extra)
	}

	resource.Test(t, testAccCaseFor(
		resource.TestStep{Config: config("")},
		resource.TestStep{
			PreConfig: func() {
				if err := testAccUpgradeOutside(t, cluster, chartPath, name, map[string]any{"message": "cli"}, 4*time.Minute); err != nil {
					t.Fatal(err)
				}
			},
			Config:           config("install_once = true"),
			ConfigPlanChecks: expectRecordOnly(2, "deployed"),
			Check:            testAccLiveRelease(t, cluster, name, "1 2", hooks, "cli"),
		},
		resource.TestStep{Config: config("install_once = true"), ConfigPlanChecks: expectEmptyPlan()},
		resource.TestStep{
			Config: config(""),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(testReleaseAddress, plancheck.ResourceActionUpdate),
				plancheck.ExpectUnknownValue(testReleaseAddress, tfjsonpath.New("revision")),
			}},
			Check: testAccLiveRelease(t, cluster, name, "1 2 3", hooks+" "+name+"-pre-upgrade-3", "terraform"),
		},
		resource.TestStep{Config: config(""), ConfigPlanChecks: expectEmptyPlan()},
	))
}

func TestAccHelmRelease_installOnceImport(t *testing.T) {
	cluster := testAccSharedCluster(t)
	name := testAccObjectName()
	chartPath := testAccHookChart(t, "1.0.0")
	hook := name + "-post-install-1"

	config := func(src string) string {
		return testAccLocalRelease(cluster, name, src, "install_once = true\nvalues = [yamlencode({ message = \"terraform\" })]")
	}
	missing := config(filepath.Join(chartPath, "missing"))
	adopt := fmt.Sprintf("import {\n  to = %s\n  id = \"%s/default/%s\"\n}\n", testReleaseAddress, cluster, name)

	testAccInstallOutside(t, cluster, chartPath, name, map[string]any{"message": "cli"})
	untouched := testAccLiveRelease(t, cluster, name, "1", hook, "cli")

	resource.Test(t, testAccCaseFor(
		resource.TestStep{Config: config(chartPath), ExpectError: regexp.MustCompile(`already exists: import it`)},
		resource.TestStep{
			Config:           missing + adopt,
			ConfigPlanChecks: expectRecordOnly(1, "deployed"),
			Check: resource.ComposeAggregateTestCheckFunc(
				untouched,
				resource.TestCheckResourceAttr(testReleaseAddress, "install_once", "true"),
				resource.TestCheckNoResourceAttr(testReleaseAddress, "chart_digest"),
			),
		},
		resource.TestStep{Config: missing, ConfigPlanChecks: expectEmptyPlan(), Check: untouched},
		resource.TestStep{
			PreConfig: func() {
				if err := testAccHelmClient(t, cluster).Uninstall(name, true, time.Minute); err != nil {
					t.Fatal(err)
				}
				testAccKubectl(t, cluster, "delete", "job", "-n", "default", "-l", "hook-of="+name, "--wait=true")
			},
			Config:           config(chartPath),
			ConfigPlanChecks: expectAction(testReleaseAddress, plancheck.ResourceActionCreate),
			Check:            testAccLiveRelease(t, cluster, name, "1", hook, "terraform"),
		},
	))
}

// TestAccHelmRelease_installOnceRetriesAFailedInstall proves that a first install
// that failed is replaced, not taken for an installed release.
func TestAccHelmRelease_installOnceRetriesAFailedInstall(t *testing.T) {
	cluster := testAccSharedCluster(t)
	name := testAccObjectName()
	chartPath := testAccChart(t)
	config := func(timeout, image string) string {
		return fmt.Sprintf(`
resource "k3d_helm_release" "test" {
  cluster      = %q
  name         = %q
  src_path     = %q
  install_once = true
  timeout      = %q
  values       = [yamlencode({ image = %q })]
}
`, cluster, name, chartPath, timeout, image)
	}

	resource.Test(t, testAccCaseFor(
		resource.TestStep{Config: config("20s", testBadImage), ExpectError: regexp.MustCompile(`Failed to install the release`)},
		resource.TestStep{
			Config:           config("4m", testJobImage),
			ConfigPlanChecks: expectAction(testReleaseAddress, plancheck.ResourceActionReplace),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(testReleaseAddress, "status", "deployed"),
				resource.TestCheckResourceAttr(testReleaseAddress, "revision", "1"),
			),
		},
	))
}

// TestAccHelmRelease_stateFromPreviousVersion creates a release with the published
// v1.2.0, which has no install_once, and continues with this version.
func TestAccHelmRelease_stateFromPreviousVersion(t *testing.T) {
	cluster := testAccSharedCluster(t)
	name := testAccObjectName()
	chartPath := testAccHookChart(t, "1.0.0")
	untouched := testAccLiveRelease(t, cluster, name, "1", name+"-post-install-1", "from-chart")

	resource.Test(t, resource.TestCase{
		TerraformVersionChecks: testAccVersionChecks,
		Steps: []resource.TestStep{
			{
				ExternalProviders: map[string]resource.ExternalProvider{"k3d": {Source: "bitbrew-dev/k3d", VersionConstraint: "1.2.0"}},
				Config:            testAccLocalRelease(cluster, name, chartPath, ""),
			},
			{
				ProtoV6ProviderFactories: testAccFactories,
				Config:                   testAccLocalRelease(cluster, name, chartPath, ""),
				ConfigPlanChecks:         expectEmptyPlan(),
				Check:                    untouched,
			},
			{
				ProtoV6ProviderFactories: testAccFactories,
				Config:                   testAccLocalRelease(cluster, name, chartPath, "install_once = true"),
				ConfigPlanChecks:         expectRecordOnly(1, "deployed"),
				Check:                    untouched,
			},
		},
	})
}
