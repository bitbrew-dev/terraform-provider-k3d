package k3dclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/docker/docker/api/types/image"
	"github.com/k3d-io/k3d/v5/pkg/client"
	"github.com/k3d-io/k3d/v5/pkg/runtimes"
	"github.com/k3d-io/k3d/v5/pkg/runtimes/docker"
	k3d "github.com/k3d-io/k3d/v5/pkg/types"
	"golang.org/x/sync/errgroup"
)

// imageImports serializes imports, because parallel ones would share and then
// delete the same k3d tools container.
var imageImports sync.Mutex

// imageLocks holds one lock per image, so removing an image for one cluster
// cannot interrupt building or importing the same image for another.
var imageLocks sync.Map

func lockImage(ref string) func() {
	value, _ := imageLocks.LoadOrStore(ref, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// EnsureImage makes ref available on every node of a cluster. It calls build
// only if Docker lacks the image and imports only if a node lacks it, so it is
// safe to repeat after a partial failure.
func EnsureImage(ctx context.Context, clusterName, ref string, build func(context.Context) error) error {
	defer lockImage(ref)()

	cluster, err := getRawCluster(ctx, clusterName)
	if err != nil {
		return err
	}
	missing, err := nodesWithoutImage(ctx, cluster, ref)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}

	present, err := dockerHasImage(ctx, ref)
	if err != nil {
		return err
	}
	if !present {
		if err := build(ctx); err != nil {
			return err
		}
		if present, err = dockerHasImage(ctx, ref); err != nil {
			return err
		}
		if !present {
			return fmt.Errorf("image %s was built, but the Docker that runs cluster %q does not have it: set docker_host so the Docker CLI and the provider use the same Docker", ref, clusterName)
		}
	}
	return importImage(ctx, cluster, ref)
}

// importImage checks every node afterwards, because k3d only logs a failed
// import when it goes through its tools container.
func importImage(ctx context.Context, cluster *k3d.Cluster, ref string) error {
	imageImports.Lock()
	defer imageImports.Unlock()

	opts := k3d.ImageImportOpts{Mode: k3d.ImportModeAutoDetect}
	if err := client.ImageImportIntoClusterMulti(ctx, runtimes.SelectedRuntime, []string{ref}, cluster, opts); err != nil {
		return fmt.Errorf("import image %s into cluster %q: %w", ref, cluster.Name, err)
	}

	missing, err := nodesWithoutImage(ctx, cluster, ref)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("image %s is missing from %s after importing it", ref, strings.Join(missing, ", "))
	}
	return nil
}

// ImageOnAllNodes reports whether every node of a cluster has the image.
func ImageOnAllNodes(ctx context.Context, clusterName, ref string) (bool, error) {
	cluster, err := getRawCluster(ctx, clusterName)
	if err != nil {
		return false, err
	}
	missing, err := nodesWithoutImage(ctx, cluster, ref)
	return len(missing) == 0, err
}

// RemoveImage removes the image from a cluster's nodes and from Docker. A
// missing cluster or image is not an error.
func RemoveImage(ctx context.Context, clusterName, ref string) error {
	defer lockImage(ref)()

	cluster, err := getRawCluster(ctx, clusterName)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err == nil {
		if err := removeFromNodes(ctx, cluster, ref); err != nil {
			return err
		}
	}
	return removeFromDocker(ctx, ref)
}

// RemoveLocalImage removes the image from Docker only. Cluster nodes keep their
// own copy.
func RemoveLocalImage(ctx context.Context, ref string) error {
	defer lockImage(ref)()
	return removeFromDocker(ctx, ref)
}

func removeFromNodes(ctx context.Context, cluster *k3d.Cluster, ref string) error {
	name, err := nodeImageName(ref)
	if err != nil {
		return err
	}
	group, ctx := errgroup.WithContext(ctx)
	for _, node := range workloadNodes(cluster) {
		group.Go(func() error {
			present, err := nodeHasImage(ctx, node, name)
			if err != nil || !present {
				return err
			}
			if err := runtimes.SelectedRuntime.ExecInNode(ctx, node, []string{"ctr", "-n", "k8s.io", "images", "rm", name}); err != nil {
				return fmt.Errorf("remove image %s from node %s: %w", ref, node.Name, err)
			}
			return nil
		})
	}
	return group.Wait()
}

func nodesWithoutImage(ctx context.Context, cluster *k3d.Cluster, ref string) ([]string, error) {
	name, err := nodeImageName(ref)
	if err != nil {
		return nil, err
	}

	nodes := workloadNodes(cluster)
	present := make([]bool, len(nodes))
	group, ctx := errgroup.WithContext(ctx)
	for i, node := range nodes {
		group.Go(func() error {
			var err error
			present[i], err = nodeHasImage(ctx, node, name)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}

	var missing []string
	for i, node := range nodes {
		if !present[i] {
			missing = append(missing, node.Name)
		}
	}
	return missing, nil
}

// nodeHasImage compares output, because ctr exits with 0 when nothing matches.
func nodeHasImage(ctx context.Context, node *k3d.Node, name string) (bool, error) {
	logs, err := runtimes.SelectedRuntime.ExecInNodeGetLogs(ctx, node, []string{"ctr", "-n", "k8s.io", "images", "ls", "-q", "name==" + name})
	if err != nil {
		return false, fmt.Errorf("list images on node %s: %w", node.Name, err)
	}
	output, err := io.ReadAll(logs)
	if err != nil {
		return false, fmt.Errorf("read images on node %s: %w", node.Name, err)
	}
	return strings.TrimSpace(string(output)) == name, nil
}

func workloadNodes(cluster *k3d.Cluster) []*k3d.Node {
	var nodes []*k3d.Node
	for _, node := range cluster.Nodes {
		if node.Role == k3d.ServerRole || node.Role == k3d.AgentRole {
			nodes = append(nodes, node)
		}
	}
	return nodes
}

// nodeImageName expands a short name the way containerd stores it, such as
// docker.io/library/app:tag for app:tag.
func nodeImageName(ref string) (string, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", fmt.Errorf("parse image %q: %w", ref, err)
	}
	return named.String(), nil
}

func dockerHasImage(ctx context.Context, ref string) (bool, error) {
	api, err := docker.GetDockerClient()
	if err != nil {
		return false, fmt.Errorf("create docker client: %w", err)
	}
	defer func() { _ = api.Close() }()

	if _, err := api.ImageInspect(ctx, ref); err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspect image %s: %w", ref, err)
	}
	return true, nil
}

// removeFromDocker leaves an image that a container outside the cluster uses.
func removeFromDocker(ctx context.Context, ref string) error {
	api, err := docker.GetDockerClient()
	if err != nil {
		return fmt.Errorf("create docker client: %w", err)
	}
	defer func() { _ = api.Close() }()

	_, err = api.ImageRemove(ctx, ref, image.RemoveOptions{})
	if err != nil && !errdefs.IsNotFound(err) && !errdefs.IsConflict(err) {
		return fmt.Errorf("remove image %s: %w", ref, err)
	}
	return nil
}
