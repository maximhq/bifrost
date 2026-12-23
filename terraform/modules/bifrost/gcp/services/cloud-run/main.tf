# ──────────────────────────────────────────────────────────────────────────────
# Cloud Run service sub-module – Bifrost on Google Cloud Run
# ──────────────────────────────────────────────────────────────────────────────

terraform {
  required_providers {
    google = {
      source = "hashicorp/google"
    }
  }
}

locals {
  # Cloud Run expects CPU as string like "1" or "2" (whole vCPUs) or "1000m"
  cpu_string = "${var.cpu}m"
  # Cloud Run expects memory as string like "512Mi"
  memory_string = "${var.memory}Mi"
}

# ──────────────────────────────────────────────────────────────────────────────
# Cloud Run v2 Service
# ──────────────────────────────────────────────────────────────────────────────

resource "google_cloud_run_v2_service" "bifrost" {
  name     = var.service_name
  project  = var.project_id
  location = var.region
  ingress  = var.ingress

  labels = var.tags

  template {
    service_account = var.service_account

    scaling {
      min_instance_count = var.desired_count
      max_instance_count = var.max_capacity
    }

    volumes {
      name = "config-volume"
      secret {
        secret = var.secret_id
        items {
          version = var.secret_version
          path    = "config.json"
        }
      }
    }

    # Cloud SQL connector mount: the instance appears as a unix socket at
    # /cloudsql/<connection name>, which is what PG_HOST points to.
    dynamic "volumes" {
      for_each = var.cloud_sql_connection_name != null ? [var.cloud_sql_connection_name] : []
      content {
        name = "cloudsql"
        cloud_sql_instance {
          instances = [volumes.value]
        }
      }
    }

    containers {
      image = var.image

      dynamic "env" {
        for_each = var.extra_environment
        content {
          name  = env.value.name
          value = env.value.value
        }
      }

      dynamic "env" {
        for_each = var.extra_secret_environment
        content {
          name = env.value.name
          value_source {
            secret_key_ref {
              secret  = env.value.secret
              version = "latest"
            }
          }
        }
      }

      command = ["/bin/sh"]
      args = [
        "-c",
        "cp /var/run/bifrost-config/config.json /app/data/config.json && exec /app/docker-entrypoint.sh /app/main",
      ]

      ports {
        container_port = var.container_port
      }

      resources {
        limits = {
          cpu    = local.cpu_string
          memory = local.memory_string
        }
      }

      # Mount config.json outside APP_DIR because Cloud Run secret volumes are read-only.
      # The startup command copies it into the writable application directory.
      volume_mounts {
        name       = "config-volume"
        mount_path = "/var/run/bifrost-config"
      }

      dynamic "volume_mounts" {
        for_each = var.cloud_sql_connection_name != null ? [1] : []
        content {
          name       = "cloudsql"
          mount_path = "/cloudsql"
        }
      }

      # Startup probe – allows time for the container to initialize
      startup_probe {
        http_get {
          path = var.health_check_path
          port = var.container_port
        }
        initial_delay_seconds = 10
        period_seconds        = 5
        timeout_seconds       = 3
        failure_threshold     = 10
      }

      # Liveness probe – restarts the container if unhealthy
      liveness_probe {
        http_get {
          path = var.health_check_path
          port = var.container_port
        }
        initial_delay_seconds = 30
        period_seconds        = 10
        timeout_seconds       = 5
        failure_threshold     = 3
      }
    }
  }

  lifecycle {
    ignore_changes = [
      labels["run.googleapis.com/startupProbeType"],
    ]
  }
}

# ──────────────────────────────────────────────────────────────────────────────
# IAM – who can invoke the service
#
# allUsers gets the invoker role only when allow_unauthenticated is set;
# otherwise the service answers only callers with a Google identity that holds
# run.invoker, such as the members in invoker_members.
# ──────────────────────────────────────────────────────────────────────────────

resource "google_cloud_run_v2_service_iam_member" "public_access" {
  count = var.allow_unauthenticated ? 1 : 0

  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_service.bifrost.name
  role     = "roles/run.invoker"
  member   = "allUsers"
}

resource "google_cloud_run_v2_service_iam_member" "invoker" {
  # Keyed by the member, so an edit elsewhere in the list never moves a
  # remaining member's grant and a duplicate is one grant. Members must be
  # known at plan time.
  for_each = toset(var.invoker_members)

  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_service.bifrost.name
  role     = "roles/run.invoker"
  member   = each.value
}

# ──────────────────────────────────────────────────────────────────────────────
# Domain Mapping (optional – when domain_name is set)
# ──────────────────────────────────────────────────────────────────────────────

resource "google_cloud_run_domain_mapping" "bifrost" {
  count = var.domain_name != null ? 1 : 0

  name     = var.domain_name
  project  = var.project_id
  location = var.region

  metadata {
    namespace = var.project_id
    labels    = var.tags
  }

  spec {
    route_name = google_cloud_run_v2_service.bifrost.name
  }
}
