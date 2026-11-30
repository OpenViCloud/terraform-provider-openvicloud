# Set it with TF_VAR_db_password, never in a .tf file.
variable "db_password" {
  type      = string
  sensitive = true
}

resource "openvicloud_function_secret" "db" {
  name  = "DB_PASSWORD"
  value = var.db_password
}
