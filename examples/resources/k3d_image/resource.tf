resource "k3d_image" "app" {
  cluster  = k3d_cluster.main.id
  name     = "acme-web"
  src_path = abspath("${path.module}/../acme-web")

  build_args = { APP_ENV = "local" }
}

resource "k3d_helm_release" "app" {
  cluster   = k3d_cluster.main.id
  namespace = k3d_namespace.app.name
  name      = "acme-web"
  src_path  = abspath("${path.module}/../acme-web/charts/acme-web")

  set = {
    "image.repository" = k3d_image.app.name
    "image.tag"        = k3d_image.app.tag
  }
}
