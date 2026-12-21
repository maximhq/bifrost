# A cluster outside the Bifrost module with the problems the module accepts
# for its own cluster: public endpoint open to every address and no secrets
# encryption. Its findings must still be reported.
resource "aws_eks_cluster" "other" {
  name     = "other"
  role_arn = "arn:aws:iam::123456789012:role/other"

  vpc_config {
    subnet_ids             = ["subnet-0123456789abcdef0"]
    endpoint_public_access = true
  }
}
