# Bifrost on GCP GKE

Deploys Bifrost as a Kubernetes workload on Google Kubernetes Engine.

## Prerequisites

- GCP project with billing enabled
- `gcloud` CLI authenticated (`gcloud auth application-default login`)
- Terraform >= 1.0
- GKE API enabled (`gcloud services enable container.googleapis.com`)

## Usage

```bash
# Copy and edit the example variables file
cp terraform.tfvars.example terraform.tfvars

# Deploy
terraform init
terraform plan
terraform apply
```

## Configuration

Two approaches can be combined:

1. **File-based** -- Set `config_json_file` to point to an existing `config.json`.
2. **Variable-based** -- Set individual variables (`config_store`, `logs_store`, `providers_config`). These override matching keys from the file.

See `terraform.tfvars.example` for examples of both.

## Exposure

`create_load_balancer` defaults to `false`, so the example creates no public Ingress; reach the dashboard with `kubectl port-forward --address 127.0.0.1 --namespace bifrost svc/<name_prefix>-service 8080:80`. Setting it to `true` adds a public plain-HTTP GCE Ingress. The example forwards `allowed_cidr` and `ingress_cidr_enforced_by_caller` to the module. The GCE Ingress has no source-range setting the module can write, so a narrow `allowed_cidr` together with `create_load_balancer = true` fails at plan until you attach a Cloud Armor security policy that allows only that range to the Ingress backend (a `BackendConfig` with `securityPolicy` on the Service) and set `ingress_cidr_enforced_by_caller = true`. `allowed_cidr` itself narrows the node firewall and a `LoadBalancer` Service. A deployment created when the default was `true` loses its Ingress and external IP on the next `terraform apply` unless `terraform.tfvars` sets `create_load_balancer = true`.

## Cleanup

```bash
terraform destroy
```
