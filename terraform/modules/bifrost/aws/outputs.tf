output "service_url" {
  description = "URL to access the Bifrost service."
  value = try(
    module.ecs[0].service_url,
    module.eks[0].service_url,
    null,
  )
}

output "health_check_url" {
  description = "URL to the Bifrost health check endpoint."
  value = try(
    module.ecs[0].health_check_url,
    module.eks[0].health_check_url,
    null,
  )
}

output "setup_token" {
  description = "Generated bootstrap token for the first admin account (ECS with generate_secrets). Returns the explicit setup_token when one is provided; otherwise returns the generated value."
  value       = var.setup_token != null ? var.setup_token : (local.generate_secrets ? random_password.setup_token[0].result : null)
  sensitive   = true
}

output "database_endpoint" {
  description = "RDS endpoint as host:port (ECS with create_database)."
  value       = local.manage_database ? aws_db_instance.bifrost[0].endpoint : null
}

output "external_url" {
  description = "Public URL of the EKS LoadBalancer Service when service_type is LoadBalancer."
  value       = try(module.eks[0].external_url, null)
}

output "cluster_name" {
  description = "EKS cluster name (EKS only), for aws eks update-kubeconfig after a targeted first apply."
  value       = try(module.eks[0].cluster_name, null)
}

output "cluster_region" {
  description = "Region the cluster was created in."
  value       = var.region
}

output "alb_dns_name" {
  description = "DNS name of the Application Load Balancer (ECS with create_load_balancer); the target for the ecs_https_hostname DNS record. null otherwise."
  value       = one(module.ecs[*].alb_dns_name)
}

output "kubernetes_namespace" {
  description = "Kubernetes namespace Bifrost runs in (EKS only), for kubectl."
  value       = try(module.eks[0].namespace, null)
}

output "kubernetes_service_name" {
  description = "Name of the Kubernetes Service in front of Bifrost (EKS only), for kubectl port-forward."
  value       = try(module.eks[0].service_name, null)
}
