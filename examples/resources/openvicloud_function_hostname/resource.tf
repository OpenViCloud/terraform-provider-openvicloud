resource "openvicloud_function_hostname" "api" {
  function_id = openvicloud_function.hello.id
  hostname    = "api.example.com"
}

# At your DNS provider: api.example.com CNAME <this value>. The status becomes Active once the record is seen and the
# certificate is issued.
output "api_cname_target" {
  value = openvicloud_function_hostname.api.cname_target
}
