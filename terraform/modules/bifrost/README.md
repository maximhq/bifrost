# Bifrost Terraform Module

Single entry point for deploying [Bifrost](https://github.com/maximhq/bifrost) on AWS, GCP, Azure, or any Kubernetes cluster. This module handles configuration merging, image resolution, and routes to the appropriate cloud-provider sub-module based on your `cloud_provider` and `service` selections.

## Usage

```hcl
module "bifrost" {
  source = "github.com/maximhq/bifrost//terraform/modules/bifrost"

  cloud_provider  = "aws"
  service         = "ecs"
  region          = "us-east-1"
  config_json_file = "${path.module}/config.json"

  # Override specific config sections via variables
  encryption_key = var.encryption_key
  auth_config = {
    admin_username = "admin"
    admin_password = var.admin_password
    is_enabled     = true
  }
  providers_config = {
    openai = {
      api_key = var.openai_api_key
    }
  }

  # Infrastructure
  cpu                  = 1024
  memory               = 2048
  desired_count        = 2
  create_load_balancer = true
  enable_autoscaling   = true
  max_capacity         = 5

  tags = {
    Environment = "production"
  }
}
```

## Provider Configuration

Unused cloud modules create nothing (`count = 0`), but Terraform still configures every provider referenced in the tree during `plan`. Through this root module a plan needs credentials for AWS, Google, and Azure at once: the `aws` provider wants a credential chain, `google` wants Application Default Credentials, and `azurerm` wants an `az login` or service principal. The `kubernetes` provider is lenient and needs nothing until a cluster resource is used.

If you only have one cloud's credentials, call that cloud's platform module directly (`./aws`, `./gcp`, `./azure`, `./kubernetes`) and pass it the resolved `config_json`; `examples/aws-ecs-postgres` and `examples/gcp-cloud-run-postgres` do exactly that.

The root module declares its own `azurerm` provider block (`features {}` plus `skip_provider_registration`) so that AWS, GCP and Kubernetes callers need no Azure configuration. Terraform treats that block as a separate provider configuration: an `azurerm` block in your own root module, including its `subscription_id`, does not configure it. Through the root module, select the Azure subscription with the environment (`ARM_SUBSCRIPTION_ID`, or `az account set`) and keep `azurerm` within `>= 3.0, < 5.0`. To pass a fully configured `azurerm` provider, call `./azure` directly.

The blocks below show the provider each cloud needs for its own resources.

**AWS (ECS / EKS):**

```hcl
provider "aws" {
  region = "us-east-1"
}

# EKS also requires the kubernetes provider
provider "kubernetes" {
  host                   = module.bifrost.cluster_endpoint
  cluster_ca_certificate = base64decode(module.bifrost.cluster_ca)
  token                  = data.aws_eks_cluster_auth.this.token
}
```

**GCP (GKE / Cloud Run):**

```hcl
provider "google" {
  project = "my-project-id"
  region  = "us-central1"
}
```

**Azure (AKS / ACI):**

```hcl
provider "azurerm" {
  features {}
}
```

**Generic Kubernetes:**

```hcl
provider "kubernetes" {
  config_path = "~/.kube/config"
}
```

## Implemented Deployments

| Cloud Provider | Service      | Description                        | Qualification |
|----------------|--------------|------------------------------------|---------------|
| `aws`          | `ecs`        | AWS Elastic Container Service      | Preview |
| `aws`          | `eks`        | AWS Elastic Kubernetes Service     | Preview |
| `gcp`          | `gke`        | Google Kubernetes Engine           | Preview |
| `gcp`          | `cloud-run`  | Google Cloud Run                   | Preview |
| `azure`        | `aks`        | Azure Kubernetes Service           | Preview |
| `azure`        | `aci`        | Azure Container Instances          | Preview |
| `kubernetes`   | `deployment` | Any existing Kubernetes cluster    | Preview |

Invalid combinations (e.g. `cloud_provider = "aws"` with `service = "gke"`) are rejected at plan time with a clear error message.

### Managed database and generated secrets

Every aws, gcp and azure target can provision its own PostgreSQL 16 and runtime secrets, which is what the one-click AWS, GCP and Azure paths use. The generic kubernetes target has no cloud API to do so:

| Variable | Default | Effect |
|----------|---------|--------|
| `create_database` | `false` | AWS: RDS PostgreSQL 16 in the service VPC, reachable from the ECS security group or (EKS) the VPC range. GCP: Cloud SQL PostgreSQL 16, mounted into Cloud Run over the connector at `/cloudsql`, or on a private IP through service networking for GKE. Azure: PostgreSQL Flexible Server 16 on a public endpoint with TLS enforced; its firewall rule is Azure's "allow Azure services" marker, which admits any Azure-hosted address (other subscriptions included), so the generated credentials are the access control. Both stores are pointed at it through `PG_HOST`, `PG_PORT`, `PG_USER`, `PG_PASSWORD`, `PG_DATABASE`, and `PG_SSL_MODE` env references unless `config_store` or `logs_store` is set explicitly or already present in the base config. `PG_PASSWORD` lives where the target keeps runtime secrets: Secrets Manager on ECS, Secret Manager on Cloud Run, a secure environment variable on ACI, and the Kubernetes Secret `<name_prefix>-runtime` on EKS, GKE and AKS (no cloud secret-manager copy there); the other `PG_*` values are plain environment variables. |
| `database_name`, `database_user` | `bifrost` | Database and application user; the password is generated and stored where the `create_database` row says for each target. |
| `database_instance_class` | `db.t4g.small` / `db-custom-1-3840` / `B_Standard_B1ms` | RDS instance class, Cloud SQL tier or Flexible Server SKU. |
| `database_storage_gb` | `20` | Disk size. Azure raises values below its 32 GB minimum. |
| `database_deletion_protection` | `false` | Protect the database from `terraform destroy` (Azure uses a `CanNotDelete` lock). Switch it back off and apply before destroying. |
| `database_skip_final_snapshot` | `true` | AWS only. Set `false` to keep a final RDS snapshot named `<name_prefix>-db-final` on destroy; independent of deletion protection. |
| `generate_secrets` | `false` | Generate `BIFROST_ENCRYPTION_KEY` and `BIFROST_SETUP_TOKEN`, inject them into the container, and reference them from `config.json`. Where they live depends on the target: Secrets Manager on ECS, Secret Manager on Cloud Run, secure environment variables on ACI, and the Kubernetes Secret `<name_prefix>-runtime` on EKS, GKE and AKS (no cloud secret-manager copy). Explicit `encryption_key` or `setup_token` values, and values already present in the base config, win. |
| `service_type` | `ClusterIP` | EKS, GKE, AKS. `LoadBalancer` provisions a public cloud load balancer; its URL is the `external_url` output. That Service is plain HTTP on port 80, so the setup token, admin password and provider keys would travel unencrypted: narrow `allowed_cidr`, put a TLS ingress or cloud load balancer in front, and switch back to `ClusterIP` once it is there. |
| `key_vault_network_default_action` | `Deny` | Azure only. `Allow` lets a Terraform runner outside the service subnet (Azure Cloud Shell) write the config secret. |
| `image_registry_credentials` | `[]` | Azure Container Instances only. Pull credentials (`server`, `username`, `password`) for a private Enterprise image; each entry becomes an `image_registry_credential` block. |
| `setup_token` | `null` | Bootstrap token for the first admin account, written to `config.json` as `setup_token`. |

Setting either flag on the generic kubernetes target fails at plan time. The generated setup token is exposed through the `setup_token` output.

### ECS HTTPS and load balancer egress

These apply to `service = "ecs"` with `create_load_balancer = true`. With the defaults the ALB has one HTTP listener that forwards and its security group sends traffic anywhere, also when `certificate_arn` is set (on ECS it is read only when `ecs_enable_https` is on).

| Variable | Default | Effect |
|----------|---------|--------|
| `ecs_enable_https` | `false` | Adds an HTTPS listener on 443 with `certificate_arn` and the `ELBSecurityPolicy-TLS13-1-2-2021-06` policy, adds a listener rule that answers every request on port 80 with a 301 redirect to `https://<ecs_https_hostname>` (at priority 1, which must be free on that listener: a rule added there outside the module makes the load balancer refuse the redirect rule, and port 80 keeps forwarding; the port 80 listener itself is not changed), admits `allowed_cidr` on 443 in the load balancer security group the module creates, and builds `service_url` and `health_check_url` from `ecs_https_hostname`. Requires a non-blank `certificate_arn` (it may come from a resource created in the same apply), `ecs_https_hostname` and `create_load_balancer`. The redirect rule depends on the HTTPS listener and that listener on the 443 rule, so turning the input on creates the redirect last, and turning it off removes the redirect first: port 80 forwards again before the HTTPS listener goes, and a failed step leaves port 80 as it was. With caller-supplied security groups (`existing_security_group_ids`) the module adds no rule: the caller's load balancer group must admit 443 before `ecs_enable_https` is turned on, or requests are redirected to a closed port. |
| `ecs_https_hostname` | `null` | Bare DNS name (no scheme, port, path or wildcard) that the certificate covers and that you point at the ALB with a CNAME or alias record. The record's target is the `alb_dns_name` output of this module and of `./aws`. |
| `restrict_load_balancer_egress` | `false` | Scopes the ALB security group's egress to the task security group on `container_port` (requests and target health checks) instead of all traffic to anywhere. The rule keeps its address. Caller-supplied security groups are never changed. |

The internet-facing ALB, the HTTP listener while `ecs_enable_https` is off, open egress (the load balancer's while `restrict_load_balancer_egress` is off, and the task's, which calls provider APIs) and the public IPs of the module's own subnets are written as accepted findings for scanners. The ALB, the ECS tasks or EKS nodes, and the RDS subnet group share one subnet list (the module's own subnets or `existing_subnet_ids`). Because the ALB is internet-facing, that list must hold public subnets on ECS with a load balancer; private task subnets behind a public ALB are not supported.

### AKS network policy

| Variable | Default | Effect |
|----------|---------|--------|
| `network_policy` | `null` | AKS only, for a cluster the module creates. `azure` or `calico` turns on that Kubernetes network policy engine; `null` sends none and leaves the choice to AKS. Turning it on for a cluster that has none updates the cluster in place; changing or removing a policy the cluster already has replaces the cluster, with its nodes and workloads, so choose it before the first apply where you can and check the plan before applying. The `azure-aks` and `azure-aks-postgres` examples expose it as a variable, shown commented in their `terraform.tfvars.example`. |

Accepted findings outside AWS: the missing AKS network policy (opt-in, above) on the cluster resource; the Key Vault ACL set to Allow and the subnet NSG rules open to `allowed_cidr` for the example callers that set them (`azure-aci-postgres`, `azure-aks-postgres`, `azure-aks`), as exact lines in `terraform/trivy-accepted-findings.txt` (caller, rule, resource and the argument that identifies it: the NSG rule's name or the vault ACL's default action) because an ignore above a module call would accept every resource in it; those findings stay reported by a plain `trivy config` scan (`.github/workflows/scripts/trivy-acceptances.test.sh --root <example root>` scans one root and compares it with the list), and another caller, another rule or another vault is not covered; the Cloud SQL public address and SSL mode only for an instance with a public address (Cloud Run, reached through the connector); and the Heroku Dockerfile's user, in `deploy/.trivyignore.yaml`, since the image inherits the non-root user of `maximhq/bifrost`.

### EKS API endpoint access

A cluster the module creates (`create_cluster = true`) keeps its Kubernetes API endpoint public, with private access on, unless you set one of these. With the defaults the cluster is sent public access on, private access on and no CIDR list. With `create_cluster = false` both are accepted and change nothing.

| Variable | Default | Effect |
|----------|---------|--------|
| `endpoint_public_access` | `true` | `false` turns the public API endpoint off. Private access stays on, so the API is then reachable only from inside the VPC: Terraform (which talks to the API through the kubernetes provider) and `kubectl` must run from a host in the VPC or in a network connected to it (VPN, Direct Connect, peering, or AWS CloudShell in VPC mode). Being in the VPC is not enough on its own: the private endpoint admits only what the cluster's security groups allow, which is the EKS cluster security group (it admits its own members, the nodes) and the group the module attaches (it admits only `container_port`). Before turning this off, allow TCP 443 from the runner's security group or its network CIDR to the cluster security group (find it with `aws eks describe-cluster --name <name_prefix>-cluster --query cluster.resourcesVpcConfig.clusterSecurityGroupId`, then add the rule with `aws ec2 authorize-security-group-ingress` or an `aws_vpc_security_group_ingress_rule` in your own configuration), or Terraform and `kubectl` time out. The one-click script runs in regular CloudShell, which is outside the VPC, so leave this on there. |
| `public_access_cidrs` | `null` | IPv4 CIDR blocks allowed to reach the public endpoint, for example your office or VPN range plus the address Terraform runs from. `null` keeps the EKS default (`0.0.0.0/0`). Ignored when `endpoint_public_access` is `false`. Each entry must be an IPv4 CIDR with a prefix length. |

EKS encrypts Kubernetes Secrets with an AWS owned key from Kubernetes 1.28 on, which is what the module relies on; a customer managed KMS key for secrets encryption is not offered, because it cannot be removed from a cluster once set. The open endpoint and the default encryption are written as accepted findings on `aws_eks_cluster.this` for scanners; the acceptance of the encryption finding covers Kubernetes 1.28 and later only.

> **Preview:** these targets have maintained Terraform implementations and mocked plan tests, but are not continuously deployed to live cloud accounts. Validate the generated plan, networking, IAM, persistence, and rollback in a non-production account before adoption.

## Configuration Merging

The module supports three ways to provide Bifrost configuration, which are merged in order of precedence:

1. **Base config file** (`config_json_file`) -- path to a `config.json` file on disk.
2. **Base config string** (`config_json`) -- complete JSON config as a string (used if no file is provided).
3. **Individual variables** (`encryption_key`, `auth_config`, `providers_config`, etc.) -- override matching top-level keys from the base config.

Individual variables always take precedence over the base config. Sensitive values passed through Terraform variables can still be stored in Terraform state. Use an encrypted remote backend with tightly restricted access, audit state reads, and avoid exposing resolved configuration in CI logs.

Set `schema_url` to write a mirrored schema location into `$schema` for isolated deployments. It accepts an HTTP(S) URL, `file://` URL, or filesystem path, and defaults to `https://www.getbifrost.ai/schema`.

### Configurable Sections

The following 18 top-level sections of the [Bifrost config schema](../../../transports/config.schema.json) are exposed as Terraform variables (the schema defines more; pass any other section through `config_json_file` or `config_json`):

| Variable             | Schema Key           | Description                                    |
|----------------------|----------------------|------------------------------------------------|
| `encryption_key`     | `encryption_key`     | Encryption key for sensitive data (Argon2id)   |
| `auth_config`        | `auth_config`        | Authentication (admin credentials, SSO)        |
| `client`             | `client`             | Client settings (CORS, logging, body size)     |
| `framework`          | `framework`          | Framework settings (pricing)                   |
| `providers_config`   | `providers`          | LLM provider configurations                   |
| `governance`         | `governance`         | Budgets, rate limits, virtual keys, teams      |
| `mcp`                | `mcp`                | Model Context Protocol settings                |
| `vector_store`       | `vector_store`       | Vector database configuration                  |
| `config_store`       | `config_store`       | Config storage (SQLite/Postgres)               |
| `logs_store`         | `logs_store`         | Logging storage (SQLite/Postgres)              |
| `cluster_config`     | `cluster_config`     | Cluster mode (peers, gossip, discovery)        |
| `scim_config`        | `scim_config`        | SCIM/SSO (Okta, Entra)                         |
| `load_balancer_config` | `load_balancer_config` | Intelligent load balancer               |
| `guardrails_config`  | `guardrails_config`  | Guardrails (rules, providers)                  |
| `plugins`            | `plugins`            | Plugin configuration array                     |
| `audit_logs`         | `audit_logs`         | Audit logging (disabled, hmac_key)             |
| `websocket`          | `websocket`          | WebSocket gateway tuning                       |
| `server`             | `server`             | HTTP server (read_buffer_size, base_path)      |

For `scim_config` with `provider = "okta"`, set `config.issuerUrl`, `config.clientId`, `config.clientSecret`, and `config.apiToken`.

## Outputs

| Output             | Description                                     |
|--------------------|--------------------------------------------------|
| `service_url`      | URL to access the deployed Bifrost service       |
| `health_check_url` | URL to the `/health` endpoint                    |
| `config_json`      | Resolved configuration JSON (sensitive, for debugging) |
| `setup_token`      | Generated first-admin token when `generate_secrets` is true (sensitive) |
| `database_endpoint` | RDS `host:port`, Cloud SQL connection name or Flexible Server FQDN when `create_database` is true |
| `external_url`     | Public URL of the Kubernetes `LoadBalancer` Service when `service_type` is `LoadBalancer` |

## Testing

Tests use Terraform's native test framework (requires Terraform >= 1.11, for `override_during` in the mocked providers; CI runs 1.17.1) with `mock_provider`, so no cloud credentials are needed. They validate configuration and planned resources; they do not prove that a live cloud deployment, upgrade, or rollback succeeds.

```bash
cd terraform/modules/bifrost
terraform init
terraform test
```

Test files are in `tests/` and cover all 7 deployment targets:

| File                        | Coverage                                         |
|-----------------------------|--------------------------------------------------|
| `root_validation.tftest.hcl`| Valid/invalid cloud_provider + service combos     |
| `config_merging.tftest.hcl` | Config precedence, schema location injection      |
| `aws_ecs.tftest.hcl`        | ECS: ALB, autoscaling, private subnets            |
| `aws_eks.tftest.hcl`        | EKS: cluster, HPA, ingress, HTTPS, nodes          |
| `aws_shared.tftest.hcl`     | VPC/SG creation vs existing, ECS isolation         |
| `gcp_gke.tftest.hcl`        | GKE: cluster, HPA, ingress, nodes, volumes         |
| `gcp_cloudrun.tftest.hcl`   | Cloud Run: public access, domain, scaling          |
| `azure_aks.tftest.hcl`      | AKS: cluster, HPA, ingress, resource groups        |
| `azure_aci.tftest.hcl`      | ACI: compute, resource groups, VNets               |
| `kubernetes.tftest.hcl`     | Generic K8s: storage class, ingress, annotations   |
| `network_inputs.tftest.hcl` | GCP/Azure: existing VPC and subnets must pair      |
| `aws_database.tftest.hcl`   | RDS: final snapshot independent of deletion protection |
| `aws_load_balancer.tftest.hcl` | ECS: ALB security group admits allowed_cidr, tasks admit only the ALB |
| `aws_ecs_https.tftest.hcl` | ECS: HTTP-only defaults, HTTPS listener and redirect to the hostname, hostname and certificate validation, HTTPS URLs, scoped ALB egress, caller security groups untouched |
| `aws_eks_endpoint.tftest.hcl` | EKS: API endpoint public by default, restricted CIDRs, public access off, CIDR validation, external cluster untouched |
| `nested_plan.tftest.hcl` with `nested_plan.test.sh` | Resources planned inside nested modules, read from the plan JSON: the AKS subnet role assignment for every network input shape, the EKS endpoint, ECS HTTPS and load balancer egress inputs passed through the root module, the AKS network policy passed through the root module and the two AKS examples, a certificate ARN computed in the same apply, and the order the ECS HTTPS resources are applied in when the input is turned on and off again (`nested_apply.tftest.hcl`, consecutive applies on mocked state) |
| `azure_database.tftest.hcl` | Flexible Server: version, storage tiers, firewall marker, delete lock, Key Vault ACL |
| `azure_aci_container.tftest.hcl` | ACI: managed env and secure env on the container, registry credentials |
| `azure_aks_network_policy.tftest.hcl` | AKS: network profile unchanged by default, network_policy reaches the cluster, validation, external cluster untouched |
| `gcp_database.tftest.hcl` | Cloud SQL: TLS-only private IP for GKE, connector for Cloud Run, Secret Manager copies for Cloud Run only |
| `kubernetes_services.tftest.hcl` | EKS/GKE/AKS: Service type, loadBalancerSourceRanges from allowed_cidr, Secret-hash rollout annotation, Secret-backed env; AKS NSG Service port |

## Examples

See the [`examples/`](../../examples/) directory for complete deployment examples for each cloud provider and service combination. The `*-postgres` examples are the one-click stacks driven by the scripts under `deploy/`: `aws-ecs-postgres`, `aws-eks-postgres`, `gcp-cloud-run-postgres`, `gcp-gke-postgres`, `azure-aci-postgres` and `azure-aks-postgres`.
