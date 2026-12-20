# Terraform Provider for k3d

[![Terraform Registry](https://img.shields.io/badge/Terraform_Registry-bitbrew--dev%2Fk3d-7B42BC)](https://registry.terraform.io/providers/bitbrew-dev/k3d/latest)
[![License: MPL-2.0](https://img.shields.io/badge/License-MPL--2.0-blue)](LICENSE)

Build a whole [k3d](https://k3d.io) platform from one configuration: the cluster, its registries, Istio or Traefik, namespaces, secrets, Helm releases, and Argo CD applications. From an empty Docker host, one `terraform apply` creates all of it.

## Quick start

You need Terraform 1.11 or later and a running Docker daemon.

```hcl
terraform {
  required_version = ">= 1.11"

  required_providers {
    k3d = {
      source  = "bitbrew-dev/k3d"
      version = "~> 1.0"
    }
  }
}

resource "k3d_cluster" "main" {
  name   = "demo"
  image  = "rancher/k3s:v1.32.4-k3s1"
  agents = 1
}

resource "k3d_namespace" "app" {
  cluster = k3d_cluster.main.id
  name    = "app"
}

output "kubeconfig" {
  value     = k3d_cluster.main.kubeconfig
  sensitive = true
}
```

```bash
terraform init
```

```bash
terraform apply
```

```bash
terraform output -raw kubeconfig > kubeconfig.yaml
```

```bash
kubectl --kubeconfig kubeconfig.yaml get nodes
```

## Why this provider

A cluster and everything inside it can share one apply. Providers that talk to the Kubernetes API during plan need the cluster to exist first, which usually means two applies.

| Rule | How it works |
|---|---|
| No API calls while planning something new | Objects connect at apply, so a cluster, a CRD, and a custom resource can all be created together |
| Secrets can stay out of state | `data_wo` and `values_wo` never reach plan or state. Bump a version number to apply new values |
| Everything is pinned | The k3s image, chart versions, and Istio version are required, and moving tags are rejected |

## Resources and data sources

| Area | Resources | Data sources |
|---|---|---|
| Cluster | `k3d_cluster`, `k3d_registry` | `k3d_cluster`, `k3d_registry`, `k3d_context` |
| Kubernetes | `k3d_namespace`, `k3d_config_map`, `k3d_secret`, `k3d_job`, `k3d_manifest` | `k3d_namespace`, `k3d_config_map`, `k3d_secret` |
| Apps and platform | `k3d_image`, `k3d_helm_release`, `k3d_istio`, `k3d_argocd_application` | |

Full reference: [Terraform Registry docs](https://registry.terraform.io/providers/bitbrew-dev/k3d/latest/docs).

## Deploying your app

Use `k3d_helm_release` with `src_path` for the chart, and pick where the image comes from:

| Image source | Use |
|---|---|
| Build it from a local folder | `k3d_image`. It loads the image into the cluster with no registry, and a code change redeploys the app on the next apply |
| Pull it from a registry, such as `ghcr.io` | Pass the image and a pinned tag to the chart. A private one also needs a pull secret |

```hcl
resource "k3d_image" "app" {
  cluster  = k3d_cluster.main.id
  name     = "my-app"
  src_path = abspath("${path.module}/../my-app")
}

resource "k3d_helm_release" "app" {
  cluster   = k3d_cluster.main.id
  namespace = k3d_namespace.app.name
  name      = "my-app"
  src_path  = abspath("${path.module}/../my-app/chart")

  set = {
    "image.repository" = k3d_image.app.name
    "image.tag"        = k3d_image.app.tag
  }
}
```

The `image.repository` and `image.tag` names depend on the chart.

### Sharing a release with a CLI

By default Terraform owns the release: after a `helm upgrade` from a CLI or CI, the next apply restores the configuration. Set `install_once` when something else owns the upgrades:

```hcl
resource "k3d_helm_release" "api" {
  cluster      = k3d_cluster.main.id
  name         = "api"
  src_path     = abspath("${path.module}/../api/chart")
  install_once = true

  lifecycle {
    prevent_destroy = true
  }
}
```

| When | What Terraform does |
|---|---|
| The release is missing, or was deleted | Installs it |
| It exists, and you import it | Records the configuration, with no new Helm revision |
| The CLI upgrades it, or an upgrade fails | Nothing. `revision` and `status` show the live release |
| You change an argument | Records it in state only |
| You turn `install_once` off | Upgrades the release to the configuration, so update that first to match what runs |
| You destroy it, or change `name`, `namespace`, or `cluster` | Uninstalls it. `prevent_destroy` guards against this |

- **The configuration can drift** from what runs, and the plan does not show it.
- **`ignore_changes` is not enough:** without `install_once`, the next apply still restores the old version. Do not combine `install_once` with `ignore_changes = all`, which can hide `install_once` itself.
- **A failed first install** is uninstalled and installed again by the next apply. If you repaired it with the CLI, run `terraform untaint` on it first.

## Managing a remote cluster by kubeconfig

Set `kubeconfig` on the provider to manage a cluster that Docker on this machine cannot see. Leave `cluster` and `kubeconfig` off the resources, and they use the provider's:

```hcl
variable "kubeconfig" {
  type      = string
  sensitive = true
  ephemeral = true
}

provider "k3d" {
  kubeconfig = var.kubeconfig
}

import {
  to = k3d_namespace.app
  id = "/app"
}

resource "k3d_namespace" "app" {
  name = "app"
}
```

The value is the contents of a kubeconfig file, not its path. You can also leave it out of the configuration and set `K3D_KUBECONFIG`:

```bash
export K3D_KUBECONFIG="$(cat kubeconfig.yaml)"
```

**Which connection is used**, first match wins:

| Order | Setting | Stored in state |
|---|---|---|
| 1 | `cluster` on the resource | Yes, only the name |
| 2 | `kubeconfig` on the resource | Yes, with its credentials |
| 3 | `kubeconfig` on the provider, then `K3D_KUBECONFIG` | No |

**Import IDs** start with an empty cluster, such as `/app` for a namespace or `/app/settings` for a config map in it. For `k3d_manifest`, start with `|`. An import fails if the object does not exist. Review the plan before applying: most resources show an update the first time, because Terraform adopts your configuration, but none should be replaced.

**Check which cluster you point at:**

- Nothing ties the state to a cluster. With another cluster's kubeconfig, refresh drops the objects it cannot find and the plan creates them there. Objects that have the same name there are changed.
- `data "k3d_context"` with no arguments shows the `name` and `host` in use.
- Keep one state per cluster, or one provider `alias` per cluster.
- Removing `cluster` from a resource that already has it replaces the object. To switch without that, remove it from state and import it again.

`k3d_cluster`, `k3d_registry`, and `k3d_image` still need Docker.

## Examples

- [examples/minimal](examples/minimal): a small cluster and an app, using public images only. Tested on every acceptance run.
- [examples/platform](examples/platform): a full platform with Istio, Argo CD, a local chart, and write-only secrets.

## Good to know

- **State holds credentials:** `k3d_cluster.kubeconfig` includes an admin client key, so use an encrypted state backend.
- **Replacing a cluster:** objects recreate with it only if they use `cluster = k3d_cluster.<name>.id`, not a literal name.
- **Remote Docker:** `docker_host` accepts `tcp://` and `ssh://`, but only local sockets are tested so far. Set `api.host` and `api.port` for a remote host.
- **Removing a cluster keeps host data:** `volumes` sources live on the Docker host and are not deleted.
- **Docker Desktop and volume folders:** deleting and recreating a `volumes` source folder that a cluster has already mounted can leave Docker Desktop with a stale path for a moment. The provider retries the create once when this happens. Keep the folder between applies to avoid the wait.

## Development

Tools and commands are managed with [mise](https://mise.jdx.dev). Install the pinned tools once, then list the commands with `mise tasks`:

```bash
mise install
```

| Command | What it does |
|---|---|
| `mise run test` | Unit tests with the race detector |
| `mise run testacc` | Acceptance tests against real clusters on local Docker. Takes about 30 minutes and needs internet access |
| `mise run validate-examples` | Validates the examples against a build of this checkout |
| `mise run docs` | Regenerates [docs](docs) from the schemas and `examples/` |
| `mise run release-check` | Validates the GoReleaser config and builds unsigned release archives into `dist/` |

### Testing a local build

Build the provider and point Terraform at it:

```bash
mise run build
```

```hcl
# ~/.terraformrc
provider_installation {
  dev_overrides {
    "bitbrew-dev/k3d" = "/path/to/terraform-provider-k3d/dist"
  }
  direct {}
}
```

With `dev_overrides`, skip `terraform init` and run `terraform plan` directly.

## Releasing

Run the `semantic-release` workflow on `main` and set `prompt` to `true`.

1. `semantic-release` picks the version from the commits, pushes the `v`-prefixed tag, and creates a draft release with the notes.
2. GoReleaser builds the zips, signs the checksums, attaches them to the draft, and publishes it.
3. The Terraform Registry picks up the release when it is published, so it never sees a release without its files.

If the GoReleaser job fails, the release stays a draft. Fix the cause and re-run the failed job.

The workflow needs the `GPG_PRIVATE_KEY` and `PASSPHRASE` repository secrets. The key must be RSA, because the Registry does not accept the default ECC type, and its public key must be added to the Registry's signing keys.

## License

[Mozilla Public License 2.0](LICENSE).
