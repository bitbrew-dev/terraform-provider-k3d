package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/bitbrew-dev/terraform-provider-k3d/internal/imagebuild"
	"github.com/bitbrew-dev/terraform-provider-k3d/internal/k3dclient"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const defaultBuildTimeout = "10m"

var (
	_ resource.Resource               = (*imageResource)(nil)
	_ resource.ResourceWithModifyPlan = (*imageResource)(nil)
)

// NewImageResource returns the k3d_image resource.
func NewImageResource() resource.Resource {
	return &imageResource{}
}

type imageResource struct{}

type imageModel struct {
	ID         types.String `tfsdk:"id"`
	Cluster    types.String `tfsdk:"cluster"`
	Name       types.String `tfsdk:"name"`
	SrcPath    types.String `tfsdk:"src_path"`
	Dockerfile types.String `tfsdk:"dockerfile"`
	BuildArgs  types.Map    `tfsdk:"build_args"`
	Target     types.String `tfsdk:"target"`
	Timeout    types.String `tfsdk:"timeout"`
	SrcDigest  types.String `tfsdk:"src_digest"`
	Tag        types.String `tfsdk:"tag"`
	Image      types.String `tfsdk:"image"`
}

func (r *imageResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_image"
}

func (r *imageResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Builds an image from a local folder and loads it into every node of a cluster, with no registry. " +
			"The tag comes from the source, so a code change plans a new tag, and passing `tag` to a `k3d_helm_release` redeploys the app in the same apply. " +
			"For an image that CI already pushes to a registry such as `ghcr.io`, skip this resource and give the chart that image and a pinned tag.\n\n" +
			"Building needs the Docker CLI with buildx on the machine running Terraform, and produces an image for the Docker host's platform. " +
			"Base images are not part of the tag, so pin them in the Dockerfile. " +
			"The chart must not use `imagePullPolicy: Always`, because there is no registry to pull from. " +
			"Replaced tags stay on the nodes, so running pods can still restart, until Kubernetes cleans up unused images.",
		Attributes: map[string]schema.Attribute{
			"id":      schema.StringAttribute{MarkdownDescription: "`<cluster>/<name>`.", Computed: true},
			"cluster": requiredReplaceString("Cluster to load the image into, usually `k3d_cluster.<name>.id`, so the image is loaded again when the cluster is replaced."),
			"name": requiredReplaceString("Image name without a tag, such as `my-app`.",
				stringCheck{description: "must be an image name without a tag or digest", check: imagebuild.CheckName}),
			"src_path": schema.StringAttribute{
				MarkdownDescription: "Folder to build, on the machine running Terraform. Use `abspath(\"${path.module}/...\")` so it does not depend on the working directory. " +
					"Every plan reads all of its files, so leave out large folders such as `node_modules` with a `.dockerignore`.",
				Required: true,
			},
			"dockerfile": schema.StringAttribute{
				MarkdownDescription: "Dockerfile, relative to `src_path` or absolute. Defaults to `Dockerfile`.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString(imagebuild.DefaultDockerfile),
			},
			"build_args": schema.MapAttribute{
				MarkdownDescription: "Build arguments. They are stored in Terraform state and can be read from the image, so never use them for secrets.",
				ElementType:         types.StringType,
				Optional:            true,
			},
			"target": schema.StringAttribute{
				MarkdownDescription: "Stage to build in a multi-stage Dockerfile. Defaults to the last one.",
				Optional:            true,
			},
			"timeout": schema.StringAttribute{
				MarkdownDescription: "How long building and loading can take. Defaults to `10m`.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString(defaultBuildTimeout),
				Validators:          []validator.String{duration()},
			},
			"src_digest": schema.StringAttribute{
				MarkdownDescription: "Digest of the source files, Dockerfile, build arguments, and target. Computed during plan.",
				Computed:            true,
			},
			"tag": schema.StringAttribute{
				MarkdownDescription: "Image tag, taken from `src_digest`. Computed during plan.",
				Computed:            true,
			},
			"image": schema.StringAttribute{
				MarkdownDescription: "Full image, as `<name>:<tag>`.",
				Computed:            true,
			},
		},
	}
}

// ModifyPlan reads only the local filesystem. It computes the tag during plan,
// so a code change shows the new tag here and in whatever uses it.
func (r *imageResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var plan imageModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(applySource(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.Plan.Set(ctx, plan)...)
}

// applySource fills every computed attribute, leaving unknown the ones that
// depend on values that are not known yet.
func applySource(ctx context.Context, data *imageModel) diag.Diagnostics {
	data.ID = types.StringUnknown()
	if !data.Cluster.IsUnknown() && !data.Name.IsUnknown() {
		data.ID = types.StringValue(objectID(data.Cluster, data.Name.ValueString()))
	}

	data.SrcDigest = types.StringUnknown()
	data.Tag = types.StringUnknown()
	data.Image = types.StringUnknown()
	if !sourceKnown(*data) {
		return nil
	}

	spec, diags := imageSpec(ctx, *data)
	if diags.HasError() {
		return diags
	}
	digest, err := imagebuild.Digest(spec)
	if err != nil {
		diags.AddAttributeError(path.Root("src_path"), "Cannot read image source", err.Error())
		return diags
	}

	data.SrcDigest = types.StringValue(digest)
	data.Tag = types.StringValue(imagebuild.Tag(digest))
	if !data.Name.IsUnknown() {
		data.Image = types.StringValue(data.Name.ValueString() + ":" + data.Tag.ValueString())
	}
	return diags
}

func sourceKnown(data imageModel) bool {
	if data.SrcPath.IsUnknown() || data.Dockerfile.IsUnknown() || data.Target.IsUnknown() || data.BuildArgs.IsUnknown() {
		return false
	}
	for value := range maps.Values(data.BuildArgs.Elements()) {
		if value.IsUnknown() {
			return false
		}
	}
	return true
}

func imageSpec(ctx context.Context, data imageModel) (imagebuild.Spec, diag.Diagnostics) {
	args, diags := stringMap(ctx, data.BuildArgs)
	return imagebuild.Spec{
		SrcPath:    data.SrcPath.ValueString(),
		Dockerfile: data.Dockerfile.ValueString(),
		BuildArgs:  args,
		Target:     data.Target.ValueString(),
	}, diags
}

func (r *imageResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan imageModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(ensureImage(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

// Update loads the new tag and keeps the old one on the nodes. Terraform
// upgrades the Helm release afterwards, and until then its pods may still
// restart on the old tag. Docker's copy of the old tag has no such use.
func (r *imageResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state imageModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(ensureImage(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)

	if state.Image.Equal(plan.Image) {
		return
	}
	if err := k3dclient.RemoveLocalImage(ctx, state.Image.ValueString()); err != nil {
		resp.Diagnostics.AddWarning("Failed to remove the replaced image from Docker", err.Error())
	}
}

// ensureImage hashes the source again, because building files that changed after
// the plan would put different content under the planned tag.
func ensureImage(ctx context.Context, data *imageModel) diag.Diagnostics {
	planned := data.SrcDigest
	diags := applySource(ctx, data)
	if diags.HasError() {
		return diags
	}
	if !planned.IsUnknown() && !planned.Equal(data.SrcDigest) {
		diags.AddAttributeError(path.Root("src_path"), "Image source changed after the plan",
			"The files in "+data.SrcPath.ValueString()+" are not the ones that were planned. Run terraform apply again.")
		return diags
	}

	timeout, err := time.ParseDuration(data.Timeout.ValueString())
	if err != nil {
		diags.AddAttributeError(path.Root("timeout"), "Invalid timeout", err.Error())
		return diags
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	spec, d := imageSpec(ctx, *data)
	diags.Append(d...)
	if diags.HasError() {
		return diags
	}
	ref := data.Image.ValueString()
	err = k3dclient.EnsureImage(ctx, data.Cluster.ValueString(), ref, func(ctx context.Context) error {
		return imagebuild.Build(ctx, spec, ref)
	})
	if err != nil {
		diags.AddError("Failed to build and load image", err.Error())
	}
	return diags
}

func (r *imageResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data imageModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	present, err := k3dclient.ImageOnAllNodes(ctx, data.Cluster.ValueString(), data.Image.ValueString())
	if err != nil && !errors.Is(err, k3dclient.ErrNotFound) {
		resp.Diagnostics.AddError("Failed to read image", err.Error())
		return
	}
	if !present {
		resp.State.RemoveResource(ctx)
	}
}

func (r *imageResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state imageModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()

	if err := k3dclient.RemoveImage(ctx, state.Cluster.ValueString(), state.Image.ValueString()); err != nil {
		resp.Diagnostics.AddError("Failed to remove image", fmt.Sprintf("%s: %s", state.Image.ValueString(), err))
	}
}
