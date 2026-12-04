terraform {
  required_version = ">= 1.11.0"
  required_providers {
    ibee = { source = "ibee/ibee" }
  }

  # The token value is kept in state in plain text. Keep state in a remote
  # backend that encrypts it at rest and limits who can read it, for example:
  # backend "s3" {
  #   bucket  = "my-terraform-state"
  #   key     = "ibee/api-tokens.tfstate"
  #   region  = "ap-south-1"
  #   encrypt = true
  # }
}

# The provider's own token (IBEE_TOKEN) needs the api-tokens.write scope. A new
# token can only get scopes, workspaces and an expiry that this token has.
provider "ibee" {}

# Scopes an API token can grant.
data "ibee_api_token_scopes" "all" {}

# Every argument change replaces the token (the old one is revoked).
resource "ibee_api_token" "ci" {
  name        = "ci-deploy"
  description = "GitHub Actions deploys"
  scopes      = ["vm.read", "vm.write"]
  # Omit workspace_ids and expires_at to use the provider token's own.
  expires_at = "2027-06-30T00:00:00Z"
}

output "api_token_scopes" {
  value = [for s in data.ibee_api_token_scopes.all.scopes : s.scope]
}

# terraform output -raw ci_token
output "ci_token" {
  value     = ibee_api_token.ci.token
  sensitive = true
}
