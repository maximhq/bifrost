# =============================================================================
# AWS EKS Service Module — Outputs
# =============================================================================

output "cluster_name" {
  description = "Name of the EKS cluster."
  value       = var.create_cluster ? aws_eks_cluster.this[0].name : null
}

output "cluster_endpoint" {
  description = "Endpoint URL of the EKS cluster API server."
  value       = var.create_cluster ? aws_eks_cluster.this[0].endpoint : null
}

output "namespace" {
  description = "Kubernetes namespace where Bifrost is deployed."
  value       = kubernetes_namespace.bifrost.metadata[0].name
}

output "service_name" {
  description = "Name of the Kubernetes service exposing Bifrost."
  value       = kubernetes_service.bifrost.metadata[0].name
}

output "service_url" {
  description = "Internal cluster URL for the Bifrost service."
  value       = "http://${kubernetes_service.bifrost.metadata[0].name}.${kubernetes_namespace.bifrost.metadata[0].name}.svc.cluster.local"
}

output "health_check_url" {
  description = "Internal cluster URL for the Bifrost health check endpoint (reaches the service directly, so no ingress prefix)."
  value       = "http://${kubernetes_service.bifrost.metadata[0].name}.${kubernetes_namespace.bifrost.metadata[0].name}.svc.cluster.local${var.health_check_path}"
}

output "external_url" {
  description = "Public URL of the LoadBalancer Service when service_type is LoadBalancer (known after apply)."
  value = var.service_type == "LoadBalancer" ? try(
    "http://${coalesce(
      try(kubernetes_service.bifrost.status[0].load_balancer[0].ingress[0].hostname, ""),
      try(kubernetes_service.bifrost.status[0].load_balancer[0].ingress[0].ip, ""),
    )}",
    null,
  ) : null
}

output "cluster_endpoint_access" {
  description = "API endpoint access sent to the managed EKS cluster (public_access, private_access, public_access_cidrs); null when create_cluster is false."
  value = var.create_cluster ? {
    public_access       = var.endpoint_public_access
    private_access      = true
    public_access_cidrs = local.public_access_cidrs
  } : null
}
