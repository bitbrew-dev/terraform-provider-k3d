package helm

import (
	"fmt"
	"regexp"

	"helm.sh/helm/v4/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/util/csaupgrade"
	"k8s.io/client-go/util/retry"
)

// fieldManager owns the fields of every release. It is the name the Helm CLI
// uses, so a release can move between the CLI and this provider.
const fieldManager = "helm"

// oldFieldManager matches the names provider releases up to v1.1.0 used, which
// were the file name of the binary. The name without a version is left out,
// because k3d_manifest and similar resources own their objects with it.
var oldFieldManager = regexp.MustCompile(`^terraform-provider-k3d_v\d`)

func init() {
	kube.ManagedFieldsManager = fieldManager
}

// ownershipClient hands fields that older provider versions own over to
// fieldManager before applying. Otherwise the apply conflicts with them, and a
// field removed from the chart stays. Conflicts with anyone else still fail.
type ownershipClient struct{ *kube.Client }

// Create migrates first too, because it also applies to objects that exist, such
// as CRDs left behind by an earlier install.
func (c ownershipClient) Create(resources kube.ResourceList, options ...kube.ClientCreateOption) (*kube.Result, error) {
	if err := migrateAll(resources); err != nil {
		return nil, err
	}
	return c.Client.Create(resources, options...)
}

// Update migrates ownership of the objects in targets, then updates them.
func (c ownershipClient) Update(originals, targets kube.ResourceList, options ...kube.ClientUpdateOption) (*kube.Result, error) {
	if err := migrateAll(targets); err != nil {
		return &kube.Result{}, err
	}
	return c.Client.Update(originals, targets, options...)
}

func migrateAll(resources kube.ResourceList) error {
	return resources.Visit(func(target *resource.Info, err error) error {
		if err != nil {
			return err
		}
		return migrateOwnership(target)
	})
}

func migrateOwnership(target *resource.Info) error {
	helper := resource.NewHelper(target.Client, target.Mapping).WithFieldManager(fieldManager)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj, err := helper.Get(target.Namespace, target.Name)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		patch, err := ownershipPatch(obj)
		if err != nil || len(patch) == 0 {
			return err
		}
		_, err = helper.Patch(target.Namespace, target.Name, types.JSONPatchType, patch, nil)
		return err
	})
	if err != nil {
		return fmt.Errorf("take over the fields of %s %s/%s from an older provider version: %w",
			target.Mapping.GroupVersionKind.Kind, target.Namespace, target.Name, err)
	}
	return nil
}

// ownershipPatch returns a patch that merges the fields of older provider
// versions into fieldManager, or nothing if they own none. The Kubernetes helper
// only merges managers that used client-side apply, so it marks them as such first.
func ownershipPatch(obj runtime.Object) ([]byte, error) {
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return nil, err
	}
	entries := accessor.GetManagedFields()
	old := sets.New[string]()
	for i, entry := range entries {
		if entry.Operation == metav1.ManagedFieldsOperationApply && entry.Subresource == "" && oldFieldManager.MatchString(entry.Manager) {
			entries[i].Operation = metav1.ManagedFieldsOperationUpdate
			old.Insert(entry.Manager)
		}
	}
	if old.Len() == 0 {
		return nil, nil
	}
	accessor.SetManagedFields(entries)
	return csaupgrade.UpgradeManagedFieldsPatch(obj, old, fieldManager)
}
