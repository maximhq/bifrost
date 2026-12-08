# shellcheck shell=bash
# EKS cluster findings: the module's own managed cluster has a public endpoint
# by default (public, provider default CIDRs) and relies on EKS's default
# secrets encryption (Kubernetes 1.28 and later); both are written acceptances
# on aws_eks_cluster.this in terraform/modules/bifrost/aws/services/eks/main.tf.

EKS_FILE="modules/bifrost/aws/services/eks/main.tf"

# case_eks_example_endpoint_findings_accepted: the EKS example root carries no
# unaccepted EKS cluster finding.
case_eks_example_endpoint_findings_accepted() {
  scan eks-example terraform/examples/aws-eks-postgres
  expect_absent eks-example AWS-0039 "$EKS_FILE"
  expect_absent eks-example AWS-0040 "$EKS_FILE"
  expect_absent eks-example AWS-0041 "$EKS_FILE"
  # The shared AWS network findings of this root (open egress, public subnets)
  # are not EKS cluster findings; nothing else may be reported.
  expect_no_other_findings eks-example AWS-0104 AWS-0164
}

# case_eks_acceptance_does_not_hide_other_clusters: a cluster outside the
# module with the same problems is still reported.
case_eks_acceptance_does_not_hide_other_clusters() {
  scan eks-other "$TESTDATA/fixtures/aws-eks-other-caller"
  expect_present eks-other AWS-0039 main.tf
  expect_present eks-other AWS-0040 main.tf
  expect_present eks-other AWS-0041 main.tf
}
