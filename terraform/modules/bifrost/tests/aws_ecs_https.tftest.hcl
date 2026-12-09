# =============================================================================
# AWS ECS behind the ALB: HTTPS listener and load balancer egress are opt-in.
# With the defaults the ALB has one HTTP listener on port 80 that forwards to
# the target group, the ALB security group admits allowed_cidr on port 80 only
# and sends traffic anywhere, and the service URLs are plain HTTP. In ECS mode
# a certificate_arn alone leaves all of that as it is. ecs_enable_https adds a
# 443 listener with that certificate, adds a rule that redirects everything on
# port 80 to ecs_https_hostname, and builds the URLs from that hostname.
# restrict_load_balancer_egress keeps the same egress rule address but scopes
# it to the task security group on the container port.
#
# Listener runs target ./aws/services/ecs, security group and output runs
# target ./aws, since a run cannot read a resource inside a nested module.
# =============================================================================

mock_provider "aws" {
  override_during = plan

  mock_data "aws_availability_zones" {
    defaults = { names = ["us-east-1a", "us-east-1b", "us-east-1c"] }
  }
  mock_data "aws_caller_identity" {
    defaults = { account_id = "123456789012" }
  }
  mock_data "aws_region" {
    defaults = { name = "us-east-1" }
  }
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}" }
  }
  mock_resource "aws_lb" {
    defaults = {
      arn      = "arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/test-alb/0123456789abcdef"
      dns_name = "test-alb-123.us-east-1.elb.amazonaws.com"
    }
  }
  mock_resource "aws_lb_target_group" {
    defaults = {
      arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/test-tg/0123456789abcdef"
    }
  }
  mock_resource "aws_security_group" {
    defaults = { id = "sg-0123456789abcdef0" }
  }
}
mock_provider "kubernetes" {}
mock_provider "random" {}

variables {
  # Shared by ./aws and ./aws/services/ecs
  config_json                  = "{}"
  image                        = "maximhq/bifrost:latest"
  container_port               = 8080
  health_check_path            = "/health"
  region                       = "us-east-1"
  name_prefix                  = "test"
  tags                         = {}
  desired_count                = 1
  cpu                          = 1024
  memory                       = 2048
  enable_autoscaling           = false
  min_capacity                 = 1
  max_capacity                 = 3
  autoscaling_cpu_threshold    = 70
  autoscaling_memory_threshold = 80
  create_cluster               = true
  create_load_balancer         = true

  # ./aws only
  service              = "ecs"
  kubernetes_namespace = "bifrost"
  node_count           = 1
  volume_size_gb       = 10
  allowed_cidr         = "203.0.113.0/24"

  # ./aws/services/ecs only
  vpc_id             = "vpc-0123456789abcdef0"
  subnet_ids         = ["subnet-aaaa", "subnet-bbbb"]
  security_group_ids = ["sg-task"]
  execution_role_arn = "arn:aws:iam::123456789012:role/test-ecs-execution"
  secret_arn         = "arn:aws:secretsmanager:us-east-1:123456789012:secret:test/config"
  log_group_name     = "/ecs/test"
}

# --- Regression: defaults keep one HTTP listener that forwards ---

run "ecs_https_default_listener_unchanged" {
  command = plan
  module { source = "./aws/services/ecs" }

  assert {
    condition     = length(aws_lb_listener.http) == 1
    error_message = "the port 80 listener keeps its address"
  }
  assert {
    condition     = aws_lb_listener.http[0].port == 80 && aws_lb_listener.http[0].protocol == "HTTP"
    error_message = "the default listener stays HTTP on port 80"
  }
  assert {
    condition     = aws_lb_listener.http[0].default_action[0].type == "forward"
    error_message = "by default port 80 forwards to the target group"
  }
  assert {
    condition     = aws_lb.bifrost[0].internal == false
    error_message = "the ALB stays internet-facing"
  }
  assert {
    condition     = output.service_url == "http://test-alb-123.us-east-1.elb.amazonaws.com"
    error_message = "the default service_url stays the HTTP ALB address"
  }
  assert {
    condition     = output.health_check_url == "http://test-alb-123.us-east-1.elb.amazonaws.com/health"
    error_message = "the default health_check_url stays the HTTP ALB address"
  }
}

run "ecs_https_default_security_groups_unchanged" {
  command = plan
  module { source = "./aws" }

  assert {
    condition     = aws_vpc_security_group_ingress_rule.load_balancer_http[0].from_port == 80 && aws_vpc_security_group_ingress_rule.load_balancer_http[0].cidr_ipv4 == "203.0.113.0/24"
    error_message = "allowed_cidr still reaches the listener on port 80"
  }
  assert {
    condition     = aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].cidr_ipv4 == "0.0.0.0/0" && aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].ip_protocol == "-1"
    error_message = "by default the ALB security group sends traffic anywhere"
  }
  assert {
    condition     = aws_vpc_security_group_egress_rule.all_outbound[0].cidr_ipv4 == "0.0.0.0/0"
    error_message = "the task security group keeps open egress (the gateway calls provider APIs)"
  }
  assert {
    condition     = output.service_url == "http://test-alb-123.us-east-1.elb.amazonaws.com"
    error_message = "the default service_url stays the HTTP ALB address"
  }
}

run "ecs_https_certificate_arn_alone_changes_nothing" {
  command = plan
  module { source = "./aws" }
  variables {
    certificate_arn = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }

  assert {
    condition     = output.service_url == "http://test-alb-123.us-east-1.elb.amazonaws.com"
    error_message = "certificate_arn without ecs_enable_https must not change the ECS service URL"
  }
  assert {
    condition     = aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].cidr_ipv4 == "0.0.0.0/0"
    error_message = "certificate_arn without the new inputs must not change the ALB egress"
  }
}

# --- New input: HTTPS on ---

run "ecs_https_on_adds_listener_and_redirect" {
  command = plan
  module { source = "./aws/services/ecs" }
  variables {
    enable_https    = true
    https_hostname  = "bifrost.example.com"
    certificate_arn = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }

  assert {
    condition     = length(aws_lb_listener.https) == 1
    error_message = "enable_https must add a 443 listener"
  }
  assert {
    condition     = aws_lb_listener.https[0].port == 443 && aws_lb_listener.https[0].protocol == "HTTPS"
    error_message = "the HTTPS listener listens on 443"
  }
  assert {
    condition     = aws_lb_listener.https[0].certificate_arn == "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
    error_message = "the HTTPS listener uses certificate_arn"
  }
  assert {
    condition     = startswith(aws_lb_listener.https[0].ssl_policy, "ELBSecurityPolicy-TLS13-")
    error_message = "the HTTPS listener uses a TLS 1.3 security policy"
  }
  assert {
    condition     = aws_lb_listener.https[0].default_action[0].type == "forward"
    error_message = "the HTTPS listener forwards to the target group"
  }
  assert {
    condition     = aws_lb_listener.http[0].default_action[0].type == "forward"
    error_message = "the port 80 listener itself is not changed; the redirect is a rule on it"
  }
  assert {
    condition     = length(aws_lb_listener_rule.http_redirect) == 1 && aws_lb_listener_rule.http_redirect[0].action[0].type == "redirect"
    error_message = "with HTTPS on, a rule on port 80 redirects instead of forwarding"
  }
  assert {
    condition     = one(aws_lb_listener_rule.http_redirect[0].condition).path_pattern[0].values == toset(["/*"])
    error_message = "the redirect rule matches every path"
  }
  assert {
    condition     = aws_lb_listener_rule.http_redirect[0].action[0].redirect[0].port == "443" && aws_lb_listener_rule.http_redirect[0].action[0].redirect[0].protocol == "HTTPS" && aws_lb_listener_rule.http_redirect[0].action[0].redirect[0].status_code == "HTTP_301"
    error_message = "the redirect goes to HTTPS on 443 with a 301"
  }
  assert {
    condition     = aws_lb_listener_rule.http_redirect[0].action[0].redirect[0].host == "bifrost.example.com"
    error_message = "the redirect names https_hostname, the name the certificate covers, not the host the client used"
  }
  assert {
    condition     = output.service_url == "https://bifrost.example.com"
    error_message = "with HTTPS on, service_url is built from the hostname"
  }
  assert {
    condition     = output.health_check_url == "https://bifrost.example.com/health"
    error_message = "with HTTPS on, health_check_url is built from the hostname"
  }
}

# The two listeners get distinct ARNs here, so the run can tell which one the
# redirect rule is attached to.
run "ecs_https_redirect_rule_sits_on_port_80_listener" {
  command = plan
  module { source = "./aws/services/ecs" }
  variables {
    enable_https    = true
    https_hostname  = "bifrost.example.com"
    certificate_arn = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }

  override_resource {
    target          = aws_lb_listener.http
    override_during = plan
    values = {
      arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:listener/app/test-alb/0123456789abcdef/1111111111111111"
    }
  }
  override_resource {
    target          = aws_lb_listener.https
    override_during = plan
    values = {
      arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:listener/app/test-alb/0123456789abcdef/2222222222222222"
    }
  }

  assert {
    condition     = aws_lb_listener.http[0].port == 80 && aws_lb_listener.https[0].port == 443
    error_message = "the overridden listeners keep their ports"
  }
  assert {
    condition     = aws_lb_listener_rule.http_redirect[0].listener_arn == "arn:aws:elasticloadbalancing:us-east-1:123456789012:listener/app/test-alb/0123456789abcdef/1111111111111111"
    error_message = "the redirect rule belongs to the port 80 listener; on the HTTPS listener it would redirect HTTPS to itself and leave port 80 forwarding"
  }
}

run "ecs_https_off_has_no_https_listener" {
  command = plan
  module { source = "./aws/services/ecs" }
  variables {
    certificate_arn = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }

  assert {
    condition     = length(aws_lb_listener.https) == 0 && length(aws_lb_listener_rule.http_redirect) == 0
    error_message = "a certificate alone adds no HTTPS listener and no redirect"
  }
  assert {
    condition     = aws_lb_listener.http[0].default_action[0].type == "forward"
    error_message = "a certificate alone keeps port 80 forwarding"
  }
}

run "ecs_https_on_through_aws_module" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https   = true
    ecs_https_hostname = "bifrost.example.com"
    certificate_arn    = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.load_balancer_https) == 1
    error_message = "HTTPS on must admit allowed_cidr on 443 at the ALB"
  }
  assert {
    condition     = aws_vpc_security_group_ingress_rule.load_balancer_https[0].from_port == 443 && aws_vpc_security_group_ingress_rule.load_balancer_https[0].to_port == 443 && aws_vpc_security_group_ingress_rule.load_balancer_https[0].cidr_ipv4 == "203.0.113.0/24"
    error_message = "the 443 rule admits allowed_cidr"
  }
  assert {
    condition     = aws_vpc_security_group_ingress_rule.load_balancer_http[0].from_port == 80
    error_message = "port 80 stays open so the redirect answers"
  }
  assert {
    condition     = output.service_url == "https://bifrost.example.com"
    error_message = "./aws must pass the HTTPS inputs to the ECS service"
  }
  assert {
    condition     = output.health_check_url == "https://bifrost.example.com/health"
    error_message = "./aws must pass the HTTPS inputs to the ECS service"
  }
}

run "ecs_https_exposes_alb_dns_name" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https   = true
    ecs_https_hostname = "bifrost.example.com"
    certificate_arn    = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }

  assert {
    condition     = output.alb_dns_name == "test-alb-123.us-east-1.elb.amazonaws.com"
    error_message = "alb_dns_name gives the DNS record target while service_url holds the HTTPS hostname"
  }
}

run "ecs_https_default_has_no_443_rule" {
  command = plan
  module { source = "./aws" }

  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.load_balancer_https) == 0
    error_message = "no 443 rule unless HTTPS is turned on"
  }
}

run "ecs_https_requires_certificate" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https   = true
    ecs_https_hostname = "bifrost.example.com"
  }
  expect_failures = [terraform_data.validate_aws_service]
}

run "ecs_https_requires_hostname" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https = true
    certificate_arn  = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }
  expect_failures = [terraform_data.validate_aws_service]
}

run "ecs_https_rejects_blank_certificate" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https   = true
    ecs_https_hostname = "bifrost.example.com"
    certificate_arn    = "  "
  }
  expect_failures = [terraform_data.validate_aws_service]
}

run "ecs_https_rejects_empty_certificate" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https   = true
    ecs_https_hostname = "bifrost.example.com"
    certificate_arn    = ""
  }
  expect_failures = [terraform_data.validate_aws_service]
}

# With HTTPS off the certificate is not read, whatever it holds.
run "ecs_https_off_accepts_any_certificate_value" {
  command = plan
  module { source = "./aws" }
  variables {
    certificate_arn = ""
  }

  assert {
    condition     = output.service_url == "http://test-alb-123.us-east-1.elb.amazonaws.com"
    error_message = "certificate_arn is not validated while ecs_enable_https is off"
  }
}

run "ecs_https_rejects_empty_hostname" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https   = true
    ecs_https_hostname = ""
    certificate_arn    = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }
  expect_failures = [var.ecs_https_hostname]
}

run "ecs_https_rejects_hostname_with_scheme" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https   = true
    ecs_https_hostname = "https://bifrost.example.com"
    certificate_arn    = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }
  expect_failures = [var.ecs_https_hostname]
}

run "ecs_https_rejects_hostname_with_path" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https   = true
    ecs_https_hostname = "bifrost.example.com/ui"
    certificate_arn    = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }
  expect_failures = [var.ecs_https_hostname]
}

run "ecs_https_rejects_hostname_with_whitespace" {
  command = plan
  module { source = "./aws" }
  variables {
    ecs_enable_https   = true
    ecs_https_hostname = " bifrost.example.com"
    certificate_arn    = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }
  expect_failures = [var.ecs_https_hostname]
}

run "ecs_https_requires_load_balancer" {
  command = plan
  module { source = "./aws" }
  variables {
    create_load_balancer = false
    ecs_enable_https     = true
    ecs_https_hostname   = "bifrost.example.com"
    certificate_arn      = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }
  expect_failures = [terraform_data.validate_aws_service]
}

# --- New input: scoped load balancer egress ---

run "ecs_egress_restricted_to_task_group_and_port" {
  command = plan
  module { source = "./aws" }
  variables {
    restrict_load_balancer_egress = true
  }

  # Distinct IDs for the two groups, so a rule on the wrong group is visible.
  override_resource {
    target          = aws_security_group.this[0]
    override_during = plan
    values          = { id = "sg-0000000000000task" }
  }
  override_resource {
    target          = aws_security_group.load_balancer[0]
    override_during = plan
    values          = { id = "sg-00000000000000alb" }
  }

  assert {
    condition     = aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].security_group_id == "sg-00000000000000alb"
    error_message = "the scoped egress rule belongs to the ALB security group"
  }
  assert {
    condition     = aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].referenced_security_group_id == "sg-0000000000000task"
    error_message = "scoped egress goes to the task security group, not back to the ALB group"
  }
  assert {
    condition     = aws_vpc_security_group_ingress_rule.container_port[0].security_group_id == "sg-0000000000000task" && aws_vpc_security_group_ingress_rule.container_port[0].referenced_security_group_id == "sg-00000000000000alb"
    error_message = "the task group admits the container port from the ALB group"
  }

  assert {
    condition     = length(aws_vpc_security_group_egress_rule.load_balancer_all_outbound) == 1
    error_message = "the egress rule keeps its resource address"
  }
  assert {
    condition     = aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].cidr_ipv4 == null
    error_message = "scoped egress sends to no CIDR"
  }
  assert {
    condition     = aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].referenced_security_group_id == aws_security_group.this[0].id
    error_message = "scoped egress goes only to the task security group"
  }
  assert {
    condition     = aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].ip_protocol == "tcp" && aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].from_port == 8080 && aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].to_port == 8080
    error_message = "scoped egress covers the container port, which the target group health check also uses (traffic-port)"
  }
  assert {
    condition     = aws_vpc_security_group_ingress_rule.container_port[0].referenced_security_group_id == aws_security_group.load_balancer[0].id && aws_vpc_security_group_ingress_rule.container_port[0].from_port == 8080
    error_message = "the task group still admits the container port from the ALB group, so health checks reach it"
  }
  assert {
    condition     = aws_vpc_security_group_egress_rule.all_outbound[0].cidr_ipv4 == "0.0.0.0/0"
    error_message = "workload egress is not scoped by this input"
  }
}

run "ecs_egress_custom_port_follows_container_port" {
  command = plan
  module { source = "./aws" }
  variables {
    container_port                = 9090
    restrict_load_balancer_egress = true
  }

  assert {
    condition     = aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].from_port == 9090 && aws_vpc_security_group_egress_rule.load_balancer_all_outbound[0].to_port == 9090
    error_message = "scoped egress follows container_port"
  }
}

run "ecs_egress_and_https_leave_caller_groups_untouched" {
  command = plan
  module { source = "./aws" }
  variables {
    existing_security_group_ids   = ["sg-caller"]
    restrict_load_balancer_egress = true
    ecs_enable_https              = true
    ecs_https_hostname            = "bifrost.example.com"
    certificate_arn               = "arn:aws:acm:us-east-1:123456789012:certificate/00000000-0000-0000-0000-000000000000"
  }

  assert {
    condition     = length(aws_security_group.this) == 0 && length(aws_security_group.load_balancer) == 0
    error_message = "caller-supplied security groups: no group is created"
  }
  assert {
    condition     = length(aws_vpc_security_group_egress_rule.load_balancer_all_outbound) == 0 && length(aws_vpc_security_group_egress_rule.all_outbound) == 0
    error_message = "caller-supplied security groups: no egress rule is added to them"
  }
  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.load_balancer_https) == 0 && length(aws_vpc_security_group_ingress_rule.load_balancer_http) == 0
    error_message = "caller-supplied security groups: no ingress rule is added to them"
  }
}
