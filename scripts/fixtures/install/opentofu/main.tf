terraform {
  required_version = ">= 1.5"
}

resource "terraform_data" "install_smoke" {
  input = "crucible-install-smoke"
}

output "install_smoke" {
  value = terraform_data.install_smoke.output
}
