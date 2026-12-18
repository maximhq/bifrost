# Resources outside the Bifrost module with the problems the module accepts
# for its own load balancer, listener, security groups and subnets. Their
# findings must still be reported.
resource "aws_lb" "other" {
  name                       = "other"
  internal                   = false
  load_balancer_type         = "application"
  drop_invalid_header_fields = true
}

resource "aws_lb_listener" "other" {
  load_balancer_arn = aws_lb.other.arn
  port              = 80
  protocol          = "HTTP"

  default_action {
    type             = "forward"
    target_group_arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/other/0123456789abcdef"
  }
}

resource "aws_security_group" "other" {
  name        = "other"
  description = "Other workload"
}

resource "aws_vpc_security_group_egress_rule" "other" {
  security_group_id = aws_security_group.other.id
  description       = "Other workload egress"
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "-1"
}

resource "aws_subnet" "other" {
  vpc_id                  = "vpc-0123456789abcdef0"
  cidr_block              = "10.1.0.0/24"
  map_public_ip_on_launch = true
}
