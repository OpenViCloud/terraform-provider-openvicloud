variable "db_password" {
  type      = string
  sensitive = true
}

resource "openvicloud_function_secret" "db" {
  name  = "DB_PASSWORD"
  value = var.db_password
}

# The zip holds the function's code (app.py with def handler(event, context)).
data "archive_file" "hello" {
  type        = "zip"
  source_dir  = "${path.module}/hello"
  output_path = "${path.module}/hello.zip"
}

resource "openvicloud_function" "hello" {
  name             = "hello"
  runtime          = "python3.15"
  handler          = "app.handler"
  filename         = data.archive_file.hello.output_path
  source_code_hash = data.archive_file.hello.output_base64sha256

  memory_mib      = 256
  timeout_seconds = 30
  min_instances   = 0
  max_instances   = 3
  schedule        = "*/5 * * * *"

  # How long one run on the schedule may last; timeout_seconds is for a call to the URL, at most 60.
  cron_timeout_seconds = 120

  environment = { LOG_LEVEL = "info" }

  # tostring(...version) pins the secret's current version, so a changed secret value deploys a new function version.
  secret_environment = {
    DB_PASSWORD = {
      secret  = openvicloud_function_secret.db.name
      version = tostring(openvicloud_function_secret.db.version)
    }
  }
}
