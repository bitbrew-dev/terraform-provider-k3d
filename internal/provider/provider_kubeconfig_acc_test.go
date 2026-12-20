package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
)

const testUnreachableDocker = "tcp://127.0.0.1:1"

// testAccExpectNotInState fails if any of the secrets is anywhere in the state.
type testAccExpectNotInState []string

func (e testAccExpectNotInState) CheckState(_ context.Context, req statecheck.CheckStateRequest, resp *statecheck.CheckStateResponse) {
	encoded, err := json.Marshal(req.State)
	if err != nil {
		resp.Error = err
		return
	}
	for _, secret := range e {
		if strings.Contains(string(encoded), secret) {
			resp.Error = errors.New("the kubeconfig is in the state")
		}
	}
}

// testAccKubeconfigSecrets returns the parts of a k3d kubeconfig that must not leak.
func testAccKubeconfigSecrets(t *testing.T, path string) testAccExpectNotInState {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`client-key-data: (\S+)`).FindSubmatch(raw)
	if match == nil {
		t.Fatal("the kubeconfig has no client key")
	}
	return testAccExpectNotInState{string(match[1]), "client-key-data"}
}

// testAccImportIDs is the import ID of each object, with no cluster in it.
func testAccImportIDs(name string) map[string]string {
	return map[string]string{
		"k3d_namespace.test":    "/" + name,
		"k3d_config_map.test":   "/default/" + name + "-cm",
		"k3d_secret.test":       "/default/" + name,
		"k3d_job.test":          "/default/" + name,
		"k3d_manifest.test":     "|v1|ConfigMap|default|" + name + "-manifest",
		"k3d_helm_release.test": "/default/" + name,
	}
}

// TestAccProviderKubeconfig_import adopts objects made outside Terraform with
// nothing but the provider's kubeconfig. Docker is unreachable throughout.
func TestAccProviderKubeconfig_import(t *testing.T) {
	cluster := testAccSharedCluster(t)
	name := testAccObjectName()
	chartPath := testAccChart(t)
	kubeconfig := testAccKubeconfigFile(t, cluster)
	secrets := testAccKubeconfigSecrets(t, kubeconfig)
	t.Setenv(dockerHostEnv, os.Getenv(dockerHostEnv))

	kubectl := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", "default"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("kubectl %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	uids := func() string {
		return kubectl("get", "namespace/"+name, "configmap/"+name+"-cm", "secret/"+name, "job/"+name, "configmap/"+name+"-manifest", "configmap/"+name,
			"-o", "jsonpath={.items[*].metadata.uid}")
	}

	kubectl("create", "namespace", name)
	kubectl("create", "configmap", name+"-cm", "--from-literal=a=1")
	kubectl("create", "secret", "generic", name, "--from-literal=a=1")
	kubectl("create", "job", name, "--image="+testJobImage, "--", "true")
	kubectl("create", "configmap", name+"-manifest", "--from-literal=key=outside")
	testAccInstallOutside(t, cluster, chartPath, name, map[string]any{"message": "outside"})
	before := uids()

	config := fmt.Sprintf(`
provider "k3d" {
  docker_host = %q
  kubeconfig  = file(%q)
}

locals {
  name = %q
}

resource "k3d_namespace" "test" {
  name = local.name
}

resource "k3d_config_map" "test" {
  name = "${local.name}-cm"
  data = { a = "1" }
}

resource "k3d_secret" "test" {
  name = local.name
  data = { a = "1" }
}

resource "k3d_job" "test" {
  name    = local.name
  image   = %q
  command = ["true"]
}

resource "k3d_manifest" "test" {
  manifest = yamlencode({
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = "${local.name}-manifest", namespace = "default" }
    data       = { key = "managed" }
  })
}

resource "k3d_helm_release" "test" {
  name     = local.name
  src_path = %q
  timeout  = "4m"
  values   = [yamlencode({ message = "managed" })]
}

data "k3d_namespace" "test" {
  name = "default"
}

data "k3d_context" "test" {}
`, testUnreachableDocker, kubeconfig, name, testJobImage, chartPath)

	var imports strings.Builder
	adopted := []plancheck.PlanCheck{}
	stored := []resource.TestCheckFunc{
		resource.TestCheckResourceAttr("data.k3d_namespace.test", "phase", "Active"),
		resource.TestCheckResourceAttr("data.k3d_context.test", "name", "k3d-"+cluster),
		testAccCheck(func() error {
			if after := uids(); after != before {
				return fmt.Errorf("objects were replaced: UIDs %s, want %s", after, before)
			}
			if got := kubectl("get", "configmap", name+"-manifest", name, "-o", "jsonpath={.items[*].data}"); strings.Contains(got, "outside") {
				return fmt.Errorf("objects still hold %s", got)
			}
			return nil
		}),
	}
	for address, id := range testAccImportIDs(name) {
		fmt.Fprintf(&imports, "import {\n  to = %s\n  id = %q\n}\n", address, id)
		action := plancheck.ResourceActionUpdate
		if address == "k3d_namespace.test" {
			action = plancheck.ResourceActionNoop
		}
		adopted = append(adopted, plancheck.ExpectResourceAction(address, action))
		stored = append(stored,
			resource.TestCheckNoResourceAttr(address, "cluster"),
			resource.TestCheckNoResourceAttr(address, "kubeconfig"))
	}

	resource.Test(t, testAccCaseFor(
		resource.TestStep{
			Config:            config + imports.String(),
			ConfigPlanChecks:  resource.ConfigPlanChecks{PreApply: adopted},
			Check:             resource.ComposeAggregateTestCheckFunc(stored...),
			ConfigStateChecks: []statecheck.StateCheck{secrets},
		},
		resource.TestStep{
			Config:           config,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
		},
	))
}

func TestAccProviderKubeconfig_errors(t *testing.T) {
	cluster := testAccSharedCluster(t)
	kubeconfig := testAccKubeconfigFile(t, cluster)
	raw, err := os.ReadFile(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	testAccWriteFile(t, dir, "unreachable", regexp.MustCompile(`server: \S+`).ReplaceAllString(string(raw), "server: https://127.0.0.1:1"))

	const importNamespace = `
import {
  to = k3d_namespace.test
  id = "/tfacc-missing"
}
`
	const namespace = `
resource "k3d_namespace" "test" {
  name = "tfacc-missing"
}
`
	configured := func(expression string) string {
		return fmt.Sprintf("provider \"k3d\" {\n  kubeconfig = %s\n}\n", expression)
	}

	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{name: "missing object", config: configured(fmt.Sprintf("file(%q)", kubeconfig)) + namespace + importNamespace, wantErr: `Cannot import non-existent remote object`},
		{name: "absent on import", config: namespace + importNamespace, wantErr: `no\s+cluster\s+to\s+connect\s+to`},
		{name: "a path", config: configured(fmt.Sprintf("%q", kubeconfig)) + namespace, wantErr: `must\s+be\s+the\s+contents`},
		{name: "unreachable", config: configured(fmt.Sprintf("file(%q)", dir+"/unreachable")) + namespace + importNamespace, wantErr: `connection\s+refused`},
		{
			name: "unknown when something must connect",
			config: "resource \"terraform_data\" \"test\" {\n  input = \"a\"\n}\n" +
				configured("terraform_data.test.output") + "data \"k3d_namespace\" \"test\" {\n  name = \"default\"\n}\n",
			wantErr: `kubeconfig\s+is\s+not\s+known\s+yet`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resource.Test(t, testAccCaseFor(resource.TestStep{
				Config:      tt.config,
				ExpectError: regexp.MustCompile(tt.wantErr),
			}))
		})
	}
}

// TestAccProviderKubeconfig_unknownAndPrecedence creates an object while the
// provider's kubeconfig is unknown, then shows that cluster still wins over it.
func TestAccProviderKubeconfig_unknownAndPrecedence(t *testing.T) {
	cluster := testAccSharedCluster(t)
	name := testAccObjectName()
	kubeconfig := testAccKubeconfigFile(t, cluster)

	resource.Test(t, testAccCaseFor(
		resource.TestStep{
			Config: fmt.Sprintf(`
resource "terraform_data" "kubeconfig" {
  input = file(%q)
}

provider "k3d" {
  kubeconfig = terraform_data.kubeconfig.output
}

resource "k3d_namespace" "test" {
  name = %q
}
`, kubeconfig, name),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("k3d_namespace.test", "id", "/"+name),
				testAccExpectKubectl(t, cluster, name, "get", "namespace", name, "-o", "jsonpath={.metadata.name}"),
			),
		},
	))

	resource.Test(t, testAccCaseFor(
		resource.TestStep{
			Config: fmt.Sprintf(`
provider "k3d" {
  kubeconfig = %q
}

resource "k3d_namespace" "cluster" {
  cluster = %q
  name    = "%s-a"
}

resource "k3d_namespace" "kubeconfig" {
  kubeconfig = file(%q)
  name       = "%s-b"
}
`, testKubeconfig("unreachable"), cluster, name, kubeconfig, name),
			Check: testAccExpectKubectl(t, cluster, name+"-a "+name+"-b", "get", "namespace", name+"-a", name+"-b", "-o", "jsonpath={.items[*].metadata.name}"),
		},
	))
}

// testAccImportWithoutCluster imports an object that is already in state again,
// through the kubeconfig in the environment.
func testAccImportWithoutCluster(t *testing.T, cluster, address, id string, check resource.ImportStateCheckFunc) resource.TestStep {
	t.Helper()
	return resource.TestStep{
		PreConfig: func() {
			raw, err := os.ReadFile(testAccKubeconfigFile(t, cluster))
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv(kubeconfigEnv, string(raw))
		},
		ResourceName:     address,
		ImportState:      true,
		ImportStateId:    id,
		ImportStateCheck: check,
	}
}
