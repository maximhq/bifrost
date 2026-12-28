output "service_url" {
  description = "Public URL of the Bifrost LoadBalancer Service when service_type is LoadBalancer (populated once the cloud load balancer is provisioned); null for ClusterIP."
  value       = module.bifrost.external_url
}

output "health_check_url" {
  description = "Health check URL on the public Service."
  value       = module.bifrost.external_url != null ? "${module.bifrost.external_url}/health" : null
}

output "setup_token" {
  description = "Bootstrap token for creating the first admin account. Read with: terraform output -raw setup_token"
  value       = module.bifrost.setup_token
  sensitive   = true
}

output "database_endpoint" {
  description = "Managed database endpoint."
  value       = module.bifrost.database_endpoint
}

output "cluster_name" {
  description = "GKE cluster name; deploy/gke/deploy.sh reads it for get-credentials."
  value       = module.bifrost.cluster_name
}

output "cluster_region" {
  description = "Cluster region; deploy/gke/deploy.sh reads it for get-credentials."
  value       = module.bifrost.cluster_region
}

output "cluster_project" {
  description = "Cluster project; deploy/gke/deploy.sh reads it for get-credentials."
  value       = module.bifrost.cluster_project
}

output "service_type" {
  description = "Kubernetes Service type of the deployment. With ClusterIP there is no public address: reach the dashboard with kubectl port-forward."
  value       = var.service_type
}

output "kubernetes_namespace" {
  description = "Kubernetes namespace Bifrost runs in."
  value       = module.bifrost.kubernetes_namespace
}

output "service_name" {
  description = "Name of the Kubernetes Service in front of Bifrost, for kubectl port-forward."
  value       = module.bifrost.kubernetes_service_name
}

