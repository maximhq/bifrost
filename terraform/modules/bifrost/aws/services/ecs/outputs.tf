output "cluster_name" {
  description = "Name of the ECS cluster."
  value       = local.cluster_name
}

output "service_name" {
  description = "Name of the ECS service."
  value       = aws_ecs_service.bifrost.name
}

output "task_definition_arn" {
  description = "ARN of the ECS task definition."
  value       = aws_ecs_task_definition.bifrost.arn
}

output "alb_dns_name" {
  description = "DNS name of the Application Load Balancer (if created)."
  value       = var.create_load_balancer ? aws_lb.bifrost[0].dns_name : null
}

output "service_url" {
  description = "URL to access the Bifrost service: https://<https_hostname> when enable_https is true, otherwise the ALB's HTTP address."
  value       = var.create_load_balancer ? local.service_base_url : null
}

output "health_check_url" {
  description = "URL to the Bifrost health check endpoint."
  value       = var.create_load_balancer ? "${local.service_base_url}${var.health_check_path}" : null
}

locals {
  # A missing https_hostname is refused by the caller's precondition; the
  # empty fallback only keeps this expression from failing first.
  service_base_url = var.enable_https ? "https://${var.https_hostname == null ? "" : var.https_hostname}" : "http://${try(aws_lb.bifrost[0].dns_name, "")}"
}

# Plain environment of the planned container (never the secrets), so the
# platform-module tests can check what reaches the task definition.
output "container_environment" {
  description = "Plain environment variables (name/value) of the Bifrost container."
  value       = local.container_environment
}
