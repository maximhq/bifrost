# Bifrost on EKS with managed PostgreSQL

The one-click EKS stack: a new cluster, one Bifrost pod behind a `ClusterIP` Service (no public address by default), RDS PostgreSQL 16 (db.t4g.small, 20 GB, encrypted, 7-day backups) for both Bifrost stores, and generated runtime secrets delivered through a Kubernetes Secret.

The fastest path is the deploy script from AWS CloudShell:

```bash
git clone --depth 1 https://github.com/maximhq/bifrost && bifrost/deploy/eks/deploy.sh
```

## Why two phases

The kubernetes provider needs a kubeconfig for a cluster that does not exist yet. The script applies the cluster first with `terraform apply -target`, writes the kubeconfig with the cloud CLI, then applies the rest. Manual users follow the same order:

```bash
cp terraform.tfvars.example terraform.tfvars
terraform init
# Phase 1: the cluster and node group only.
terraform apply \
  -target='module.bifrost.module.eks[0].aws_eks_cluster.this' \
  -target='module.bifrost.module.eks[0].aws_eks_node_group.this'
# Write the kubeconfig the kubernetes provider needs for phase 2.
aws eks update-kubeconfig --region <region> --name <name_prefix>-cluster
# Phase 2: database, Secrets and Bifrost.
terraform apply
terraform output -raw setup_token; echo
```

## What gets created

| Resource | Purpose |
|---|---|
| Network scaffold | Shared with the other targets of the platform module |
| EKS cluster and node pool | Runs the Bifrost pod |
| RDS PostgreSQL 16 (db.t4g.small, 20 GB, encrypted, 7-day backups) | Config store and log store, reachable only from inside the deployment's network |
| Kubernetes Secrets `bifrost-config` and `bifrost-runtime` (`<name_prefix>-config` and `<name_prefix>-runtime`; default prefix shown) | `config.json`; database password, encryption key, setup token |
| `ClusterIP` Service | Reached with `kubectl port-forward`, which the deploy script prints (context, namespace, Service). With `service_type = "LoadBalancer"`: a public Classic Load Balancer (the in-tree controller's default; install the AWS Load Balancer Controller for an NLB or ALB), restricted to `allowed_cidr`; the URL is the `service_url` output |

The Service has no public address by default. To reach the dashboard, run the port-forward the deploy script prints, for example `kubectl --context <context> --namespace bifrost port-forward --address 127.0.0.1 svc/<name_prefix>-service 8080:80`, then open `http://127.0.0.1:8080`. `service_type = "LoadBalancer"` in `terraform.tfvars` exposes a public plain-HTTP load balancer instead: narrow `allowed_cidr` and add TLS through an ingress controller or the cloud's managed certificates before production traffic.

**Existing deployments:** the default changed from `LoadBalancer` to `ClusterIP`, so the next `terraform apply` (or rerun of the deploy script) on a stack created with the old default removes its public load balancer and external IP. Set `service_type = "LoadBalancer"` in `terraform.tfvars` first to keep it.

Terraform state stays in this directory; move it to remote state for anything long-lived.

## Enterprise

Set `image_repository` to the registry path Maxim issued for your organization and add an image pull secret as the enterprise guide describes. Enterprise requires PostgreSQL for both stores, which this example provisions.

## Cleanup

```bash
terraform destroy
```
