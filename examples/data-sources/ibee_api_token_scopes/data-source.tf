data "ibee_api_token_scopes" "all" {}

output "api_token_scopes" {
  value = [for s in data.ibee_api_token_scopes.all.scopes : s.scope]
}
