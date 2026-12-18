package provider

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/bitbrew-dev/terraform-provider-k3d/internal/imagebuild"
	"github.com/bitbrew-dev/terraform-provider-k3d/internal/k3dclient"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

func testAccWriteSource(t *testing.T, dir, page string) {
	t.Helper()
	testAccWriteFile(t, dir, "Dockerfile", "FROM "+testJobImage+"\nCOPY page.txt /page.txt\n")
	testAccWriteFile(t, dir, "page.txt", page)
}

func testAccImageRef(t *testing.T, name, dir string) string {
	t.Helper()
	digest, err := imagebuild.Digest(imagebuild.Spec{SrcPath: dir})
	if err != nil {
		t.Fatal(err)
	}
	return name + ":" + imagebuild.Tag(digest)
}

// testAccImageInDocker does not use the provider, so it can also check that a
// destroy removed the image.
func testAccImageInDocker(ref string) bool {
	return exec.Command("docker", "image", "inspect", ref).Run() == nil
}

func testAccImageOnNodes(cluster string, ref *string, want bool) resource.TestCheckFunc {
	return testAccCheck(func() error {
		got, err := k3dclient.ImageOnAllNodes(context.Background(), cluster, *ref)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("image %s on every node = %t, want %t", *ref, got, want)
		}
		return nil
	})
}

// TestAccImage_redeploysOnCodeChange covers the whole flow: one apply creates
// the cluster, builds and loads the image, and deploys it with a chart.
func TestAccImage_redeploysOnCodeChange(t *testing.T) {
	testAccRequire(t)
	name := testAccName(t)
	imageName := name + "-app"
	source := t.TempDir()
	chartPath := testAccChart(t)
	testAccWriteSource(t, source, "one")
	first := testAccImageRef(t, imageName, source)
	second := ""

	config := func(clusterEnv string) string {
		return fmt.Sprintf(`
resource "k3d_cluster" "test" {
  name    = %q
  image   = %q
  agents  = 1
  traefik = false
  %s
}

resource "k3d_image" "test" {
  cluster  = k3d_cluster.test.id
  name     = %q
  src_path = %q
}

resource "k3d_helm_release" "test" {
  cluster  = k3d_cluster.test.id
  name     = "demo"
  src_path = %q
  timeout  = "4m"
  set      = { image = k3d_image.test.image }
}
`, name, testImage, clusterEnv, imageName, source, chartPath)
	}
	page := func(want string) resource.TestCheckFunc {
		return testAccExpectKubectl(t, name, want, "exec", "-n", "default", "deploy/demo", "--", "cat", "/page.txt")
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccFactories,
		TerraformVersionChecks:   testAccVersionChecks,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(testAccClusterGone(name), func(*terraform.State) error {
			for _, ref := range []string{first, second} {
				if testAccImageInDocker(ref) {
					return fmt.Errorf("image %s was left in Docker", ref)
				}
			}
			return nil
		}),
		Steps: []resource.TestStep{
			{
				Config: config(""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("k3d_image.test", "id", name+"/"+imageName),
					resource.TestCheckResourceAttr("k3d_image.test", "image", first),
					testAccImageOnNodes(name, &first, true),
					page("one"),
				),
			},
			{
				PreConfig: func() {
					testAccWriteSource(t, source, "two")
					second = testAccImageRef(t, imageName, source)
				},
				Config: config(""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("k3d_image.test", plancheck.ResourceActionUpdate),
						plancheck.ExpectResourceAction("k3d_helm_release.test", plancheck.ResourceActionUpdate),
						testAccExpectPlannedImage{&second},
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					testAccImageOnNodes(name, &second, true),
					testAccImageOnNodes(name, &first, true),
					page("two"),
				),
			},
			{
				Config: config(`env = [{ name = "REPLACED", value = "1" }]`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("k3d_cluster.test", plancheck.ResourceActionReplace),
						plancheck.ExpectResourceAction("k3d_image.test", plancheck.ResourceActionReplace),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(testAccImageOnNodes(name, &second, true), page("two")),
			},
		},
	})
}

// testAccExpectPlannedImage checks that the new tag is already known in the
// plan. It holds a pointer, because the tag exists only once a step has started.
type testAccExpectPlannedImage struct{ ref *string }

// CheckPlan compares the planned image with the expected reference.
func (e testAccExpectPlannedImage) CheckPlan(ctx context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	plancheck.ExpectKnownValue("k3d_image.test", tfjsonpath.New("image"), knownvalue.StringExact(*e.ref)).CheckPlan(ctx, req, resp)
}

func TestAccImage_driftAndFailures(t *testing.T) {
	testAccRequire(t)
	cluster := testAccSharedCluster(t)
	imageName := testAccName(t)
	source := t.TempDir()
	testAccWriteSource(t, source, "drift")
	ref := testAccImageRef(t, imageName, source)

	config := func(name, extra string) string {
		return fmt.Sprintf(`
resource "k3d_image" "test" {
  cluster  = %q
  name     = %q
  src_path = %q
  %s
}
`, cluster, name, source, extra)
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccFactories,
		TerraformVersionChecks:   testAccVersionChecks,
		CheckDestroy: func(s *terraform.State) error {
			if testAccImageInDocker(ref) {
				return fmt.Errorf("image %s was left in Docker", ref)
			}
			return testAccImageOnNodes(cluster, &ref, false)(s)
		},
		Steps: []resource.TestStep{
			{Config: config(imageName+":1.0", ""), ExpectError: regexp.MustCompile("must not include a tag")},
			{Config: config(imageName, `dockerfile = "missing"`), ExpectError: regexp.MustCompile("Cannot read image source")},
			{Config: config(imageName, `target = "missing"`), ExpectError: regexp.MustCompile(`(?s)Failed to build and load image.*missing`)},
			{Config: config(imageName, ""), Check: testAccImageOnNodes(cluster, &ref, true)},
			{
				PreConfig: func() {
					node := "k3d-" + cluster + "-server-0"
					out := testAccDocker(t, "exec", node, "ctr", "-n", "k8s.io", "images", "rm", "docker.io/library/"+ref)
					if !strings.Contains(out, ref) {
						t.Fatalf("image was not removed from %s: %s", node, out)
					}
				},
				Config: config(imageName, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("k3d_image.test", plancheck.ResourceActionCreate)},
				},
				Check: testAccImageOnNodes(cluster, &ref, true),
			},
		},
	})
}
