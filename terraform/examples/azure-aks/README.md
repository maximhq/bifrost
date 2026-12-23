# Bifrost on Azure AKS

Deploys Bifrost as a Kubernetes workload on Azure Kubernetes Service.

## Prerequisites

- Azure subscription
- Azure CLI authenticated (`az login`)
- Terraform >= 1.0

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

`create_load_balancer` defaults to `false`, so the example creates no public Ingress; reach the dashboard with `kubectl port-forward --address 127.0.0.1 --namespace bifrost svc/<name_prefix>-service 8080:80`. Setting it to `true` together with `domain_name` adds a plain-HTTP Ingress of class `nginx` for an ingress-nginx controller you install. The example forwards `allowed_cidr` to the module, which writes a narrow range as the ingress-nginx annotation `nginx.ingress.kubernetes.io/whitelist-source-range` on that Ingress and as the subnet NSG rule. ingress-nginx compares the address it sees, so its controller Service needs `externalTrafficPolicy: Local` (or proxy protocol) behind the Azure load balancer. A service tag cannot be written as that allowlist, so with a tag the plan fails until you set `ingress_cidr_enforced_by_caller = true`; the module then writes no allowlist, and admitting only that range (your own NSG or controller policy) is your responsibility. The plan cannot see whether the controller keeps client addresses: check that yourself, and with a controller that sees node addresses enforce the range another way before setting the same flag. The earlier default (`create_load_balancer = true`) created no Ingress, because the example could not pass a `domain_name`, so an existing deployment plans no Ingress change from the new default.

## Cleanup

```bash
terraform destroy
```
