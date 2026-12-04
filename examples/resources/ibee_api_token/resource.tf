# The token value is stored in Terraform state: use a remote backend that encrypts state.
resource "ibee_api_token" "ci" {
  name          = "ci-deploy"
  description   = "GitHub Actions deploys"
  scopes        = ["vm.read", "vm.write"]
  workspace_ids = ["907479"]
  expires_at    = "2027-06-30T00:00:00Z"
}

output "ci_token" {
  value     = ibee_api_token.ci.token
  sensitive = true
}
