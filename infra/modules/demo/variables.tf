variable "resource_group" {
  type = object({ id = string, name = string, location = string })
}

variable "environment_name" { type = string }

variable "app_name" {
  type = string
}

variable "image_tag" {
  type = string
}
variable "secrets" {
  type      = map(string)
  sensitive = true
  default   = {}
}
