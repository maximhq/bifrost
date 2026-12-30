# shellcheck shell=bash
# Shared AWS and ECS findings: the public load balancer (it is the gateway), the
# HTTP listener while ecs_enable_https is off, open egress of the load balancer
# group while restrict_load_balancer_egress is off and of the workload group
# (the gateway calls provider APIs), and public IPs on the module's subnets.
# Each is a written acceptance on the resource in terraform/modules/bifrost/aws.

AWS_FILE="modules/bifrost/aws/main.tf"
ECS_FILE="modules/bifrost/aws/services/ecs/main.tf"

# case_aws_ecs_postgres_example_findings_accepted: the ECS Postgres example
# root carries no unaccepted AWS finding.
case_aws_ecs_postgres_example_findings_accepted() {
  scan ecs-pg-example terraform/examples/aws-ecs-postgres
  expect_absent ecs-pg-example AWS-0053 "$ECS_FILE"
  expect_absent ecs-pg-example AWS-0054 "$ECS_FILE"
  expect_absent ecs-pg-example AWS-0104 "$AWS_FILE"
  expect_absent ecs-pg-example AWS-0164 "$AWS_FILE"
  expect_no_other_findings ecs-pg-example
}

# case_aws_ecs_example_findings_accepted: the ECS example through the root
# module carries no unaccepted AWS finding.
case_aws_ecs_example_findings_accepted() {
  scan ecs-example terraform/examples/aws-ecs
  expect_absent ecs-example AWS-0104 "$AWS_FILE"
  expect_absent ecs-example AWS-0164 "$AWS_FILE"
  expect_no_other_findings ecs-example
}

# case_aws_eks_example_shared_findings_accepted: the shared AWS network
# findings are accepted for the EKS example too.
case_aws_eks_example_shared_findings_accepted() {
  scan eks-shared-example terraform/examples/aws-eks-postgres
  expect_absent eks-shared-example AWS-0104 "$AWS_FILE"
  expect_absent eks-shared-example AWS-0164 "$AWS_FILE"
  expect_no_other_findings eks-shared-example
}

# case_aws_acceptances_do_not_hide_other_resources: resources outside the
# module with the same problems are still reported.
case_aws_acceptances_do_not_hide_other_resources() {
  scan aws-other "$TESTDATA/fixtures/aws-other-caller"
  expect_present aws-other AWS-0053 main.tf
  expect_present aws-other AWS-0054 main.tf
  expect_present aws-other AWS-0104 main.tf
  expect_present aws-other AWS-0164 main.tf
}
