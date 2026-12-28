# Bifrost on AWS ECS

Deploys Bifrost as an ECS Fargate service with optional ALB and autoscaling.

## Prerequisites

- AWS account with appropriate permissions
- AWS CLI configured (`aws configure`)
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

## Access

`allowed_cidr` (default `0.0.0.0/0`) is the source range the ALB security group admits with `create_load_balancer`, or the task security group without one. Set your VPN or office range for production. ECS takes an IPv4 range or address.

## Cleanup

```bash
terraform destroy
```
