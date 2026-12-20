variable "region" {
  description = "AWS region to deploy into."
  type        = string
  default     = "us-east-1"
}

variable "image_tag" {
  description = "Bifrost Docker image tag."
  type        = string
  default     = "latest"
}

variable "image_digest" {
  description = "Image digest (sha256:<64 hex>). When set, the image is pinned as <image_repository>@<image_digest> and image_tag is ignored. Use the digest of the multi-arch index so every node architecture resolves."
  type        = string
  default     = null
  validation {
    condition     = var.image_digest == null || can(regex("^sha256:[0-9a-f]{64}$", var.image_digest))
    error_message = "image_digest must be null or sha256: followed by 64 lowercase hex characters."
  }
}

variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
  default     = "bifrost"
}

# --- Config: file-based ---

variable "config_json_file" {
  description = "Path to a Bifrost config.json file. Variables below override matching keys."
  type        = string
  default     = null
}

# --- Config: variable-based overrides ---

variable "config_store" {
  description = "Config store configuration (type: sqlite/postgres)."
  type        = any
  default     = null
}

variable "logs_store" {
  description = "Logs store configuration (type: sqlite/postgres)."
  type        = any
  default     = null
}

variable "providers_config" {
  description = "LLM provider configurations (openai, anthropic, bedrock, etc.)."
  type        = any
  default     = null
}

# --- Compute ---

variable "desired_count" {
  description = "Number of ECS tasks."
  type        = number
  default     = 1
}

variable "cpu" {
  description = "CPU units for the ECS task (256-4096)."
  type        = number
  default     = 512
}

variable "memory" {
  description = "Memory in MB for the ECS task."
  type        = number
  default     = 1024
}

variable "create_load_balancer" {
  description = "Create an Application Load Balancer in front of the service."
  type        = bool
  default     = false
}

# --- Autoscaling ---

variable "enable_autoscaling" {
  description = "Enable ECS service autoscaling."
  type        = bool
  default     = false
}

variable "min_capacity" {
  description = "Minimum number of tasks when autoscaling is enabled."
  type        = number
  default     = 1
}

variable "max_capacity" {
  description = "Maximum number of tasks when autoscaling is enabled."
  type        = number
  default     = 10
}

variable "allowed_cidr" {
  description = "Source range allowed to reach Bifrost: the ALB security group with create_load_balancer, otherwise the task security group. An IPv4 range or address, or *; the default admits every address."
  type        = string
  default     = "0.0.0.0/0"
}
