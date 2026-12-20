# Bifrost Terraform Modules

Deploy Bifrost on AWS, GCP, Azure, or any Kubernetes cluster using a single Terraform module.

## Quick Start

Reference the module directly from GitHub. Pin to a specific release tag using `?ref=`:

```hcl
module "bifrost" {
  source         = "github.com/maximhq/bifrost//terraform/modules/bifrost?ref=terraform/v0.1.0"
  cloud_provider = "aws"       # "aws" | "gcp" | "azure" | "kubernetes"
  service        = "ecs"       # AWS: "ecs" | "eks", GCP: "gke" | "cloud-run", Azure: "aks" | "aci", K8s: "deployment"
  region         = "us-east-1"
  image_tag      = "v1.4.6"

  # Option A: Provide a config.json file
  config_json_file = "./config.json"

  # Option B: Build config from Terraform variables (overrides matching keys from file)
  providers_config = {
    openai = { keys = [{ value = var.openai_key, weight = 1 }] }
  }
  config_store = {
    enabled = true
    type    = "postgres"
    config  = { host = var.db_host, port = "5432", user = "bifrost", password = var.db_password, db_name = "bifrost" }
  }
}
```

## Supported Deployments

| Cloud | Service | Description |
|-------|---------|-------------|
| AWS | `ecs` | ECS Fargate with ALB, Secrets Manager, auto-scaling |
| AWS | `eks` | EKS with K8s Deployment, PVC for SQLite, HPA |
| GCP | `gke` | GKE with K8s Deployment, persistent disk, HPA |
| GCP | `cloud-run` | Cloud Run v2 with Secret Manager, auto-scaling |
| Azure | `aks` | AKS with K8s Deployment, managed disk, HPA |
| Azure | `aci` | Azure Container Instances (single instance, dev/test, public address only) |
| Kubernetes | `deployment` | Any K8s cluster with Deployment, PVC, HPA, Ingress |

The Bifrost container serves plain HTTP and the modules add no TLS certificates. Cloud Run serves its URL over HTTPS, and ECS adds an HTTPS listener with `ecs_enable_https`; elsewhere terminate TLS at your own load balancer, ingress controller or reverse proxy in front of Bifrost.

## Configuration

Bifrost config can come from two sources simultaneously. Terraform variables override matching keys from the base file.

1. **File-based**: Set `config_json_file` to a path or `config_json` to a raw JSON string.
2. **Variable-based**: Set individual variables (`config_store`, `logs_store`, `providers_config`, `auth_config`, etc.) corresponding to top-level keys in [config.schema.json](../transports/config.schema.json).

The following 18 top-level sections of the schema are exposed as Terraform variables (the schema defines more; pass any other section through `config_json_file` or `config_json`):
`encryption_key`, `auth_config`, `client`, `framework`, `providers_config`, `governance`, `mcp`, `vector_store`, `config_store`, `logs_store`, `cluster_config`, `scim_config`, `load_balancer_config`, `guardrails_config`, `plugins`, `audit_logs`, `websocket`, `server`.

To serve Bifrost under a URL prefix, set `server = { base_path = "/bifrost" }`. Variables replace the matching top-level key of the base file, not individual fields, so if your `config.json` already has a `server` section (for example `read_buffer_size`), repeat those fields in the override alongside `base_path` or set `base_path` in the file instead. On the Kubernetes targets (EKS, GKE, AKS, generic Kubernetes) also set `ingress_path = "/bifrost"` so the ingress routes the prefix; ECS, Cloud Run and ACI ignore `ingress_path`, so route the prefix on your own load balancer or proxy there. Probes keep using `/health`.

For `scim_config` with `provider = "okta"`, include `config.issuerUrl`, `config.clientId`, `config.clientSecret`, and `config.apiToken`.

## Provider Configuration

The root module references every cloud's resources (the unused clouds have `count = 0`), and Terraform configures every provider it references during `plan`. A plan through the root module therefore needs working credentials for AWS, Google, and Azure at the same time, even when only one cloud receives resources.

To deploy to one cloud with only that cloud's credentials, call its platform module directly: `modules/bifrost/aws`, `modules/bifrost/gcp`, `modules/bifrost/azure`, or `modules/bifrost/kubernetes`. They take the resolved `config_json` string instead of the per-section variables. [`examples/aws-ecs-postgres`](examples/aws-ecs-postgres/), [`examples/gcp-cloud-run-postgres`](examples/gcp-cloud-run-postgres/) and [`examples/azure-aci-postgres`](examples/azure-aci-postgres/) show the pattern, including the config merge.

See the [module README](modules/bifrost/README.md#provider-configuration) for provider configuration examples per cloud.

## Testing

The module includes native Terraform tests (requires Terraform >= 1.11) that run with mocked providers -- no cloud credentials needed:

```bash
cd modules/bifrost
terraform init
terraform test
```

Tests cover all 7 deployment targets across 13 test files. See the [module README](modules/bifrost/README.md#testing) for details.

## Directory Structure

```text
terraform/
  modules/bifrost/              # Top-level module (the only thing you call)
    aws/                        # AWS platform (VPC, SG, IAM, Secrets Manager)
      services/ecs/             # ECS Fargate
      services/eks/             # EKS + K8s resources
    gcp/                        # GCP platform (VPC, firewall, Secret Manager, SA)
      services/gke/             # GKE + K8s resources
      services/cloud-run/       # Cloud Run v2
    azure/                      # Azure platform (VNet, NSG, Key Vault, identity)
      services/aks/             # AKS + K8s resources
      services/aci/             # Azure Container Instances
    kubernetes/                 # Generic K8s (any cluster, no cloud APIs)
  examples/
    aws-ecs/                    # Deploy on ECS Fargate
    aws-ecs-postgres/           # ECS Fargate + RDS + ALB (the one-click AWS stack)
    aws-eks-postgres/           # EKS + RDS + ClusterIP Service, reached with kubectl port-forward (the one-click EKS stack)
    gcp-gke/                    # Deploy on GKE
    gcp-cloud-run-postgres/     # Cloud Run + Cloud SQL (the one-click GCP stack)
    gcp-gke-postgres/           # GKE + Cloud SQL private IP + ClusterIP Service, reached with kubectl port-forward (the one-click GKE stack)
    azure-aks/                  # Deploy on AKS
    azure-aci-postgres/         # Container Instances + Flexible Server (the one-click Azure stack)
    azure-aks-postgres/         # AKS + Flexible Server + ClusterIP Service, reached with kubectl port-forward (the one-click AKS stack)
    kubernetes/                 # Deploy on any K8s cluster
```

## Examples

Each example directory contains `main.tf`, `variables.tf`, `outputs.tf`, `terraform.tfvars.example`, and a `README.md`.

```bash
cd examples/aws-ecs
cp terraform.tfvars.example terraform.tfvars
# Edit terraform.tfvars with your values
terraform init
terraform plan
terraform apply
```

## Key Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `cloud_provider` | (required) | `"aws"`, `"gcp"`, `"azure"`, or `"kubernetes"` |
| `service` | (required) | Service type (see table above) |
| `region` | (required) | Cloud region |
| `image_tag` | `"latest"` | Bifrost Docker image tag |
| `desired_count` | `1` | Number of replicas |
| `cpu` | `512` | CPU units (ECS) or millicores (K8s) |
| `memory` | `1024` | Memory in MB |
| `create_load_balancer` | `false` | Create a load balancer |
| `enable_autoscaling` | `false` | Enable auto-scaling |
| `create_cluster` | `true` | Create new cluster (set `false` to use existing) |
| `storage_class_name` | `"standard"` | K8s StorageClass for PVC (generic K8s only) |
| `ingress_class_name` | `"nginx"` | Ingress controller class (generic K8s only) |
| `ingress_annotations` | `{}` | Ingress annotations (generic K8s only) |
| `ingress_path` | `"/"` | Ingress path prefix routed to Bifrost (EKS, GKE, AKS, generic K8s); match `server.base_path` to serve under a prefix |
| `create_database` | `false` | Provision RDS (AWS), Cloud SQL (GCP) or Flexible Server (Azure) PostgreSQL 16 and point both stores at it; every aws, gcp and azure target |
| `generate_secrets` | `false` | Generate and inject `BIFROST_ENCRYPTION_KEY` and `BIFROST_SETUP_TOKEN`; every aws, gcp and azure target |
| `service_type` | `"ClusterIP"` | Kubernetes Service type on EKS, GKE, AKS; `LoadBalancer` exposes a public URL in `external_url` |
| `image_repository` | `"maximhq/bifrost"` | Image repository; set to your private registry path for Bifrost Enterprise |
| `image_digest` | `null` | `sha256:<64 hex>`; pins the image as `<image_repository>@<image_digest>` and wins over `image_tag` |
| `allowed_cidr` | `"0.0.0.0/0"` | Source range for the service; on generic Kubernetes an nginx Ingress gets the allowlist annotation and other classes need `ingress_cidr_enforced_by_caller` |
| `gke_master_authorized_cidr` | `"0.0.0.0/0"` | Range allowed to reach the GKE control plane |
| `cloud_run_allow_unauthenticated` | `false` | Grant `allUsers` the Cloud Run invoker role (public URL) |
| `cloud_run_ingress` | `"INGRESS_TRAFFIC_ALL"` | Cloud Run ingress setting |
| `cloud_run_invoker_members` | `[]` | IAM members granted the Cloud Run invoker role |
| `database_allow_azure_services` | `true` | Keep the Azure-wide Flexible Server firewall rule; set `false` with `database_allowed_ips` for a narrower one |
| `database_allowed_ips` | `[]` | Single IPv4 addresses the Flexible Server firewall admits |

## Outputs

| Output | Description |
|--------|-------------|
| `service_url` | URL to access Bifrost |
| `health_check_url` | Health endpoint URL |
| `setup_token` | Generated first-admin token (sensitive, with `generate_secrets`) |
| `database_endpoint` | RDS `host:port`, Cloud SQL connection name or Flexible Server FQDN (with `create_database`) |
| `external_url` | Public URL of the `LoadBalancer` Service on EKS, GKE, AKS (with `service_type = "LoadBalancer"`) |
