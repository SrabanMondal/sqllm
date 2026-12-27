terraform {
  required_providers {
    azurerm = {
      source  = "hashicorp/azurerm"
      version = "~> 5.16"
    }
    azapi = {
      source  = "azure/azapi"
      version = "~> 2.14"
    }
  }
  backend "azurerm" {
    storage_account_name = "sttfsqllm7528"
    container_name       = "tfstate"
    key                  = "sqllm-staging.tfstate"
    use_azuread_auth     = true
  }
}

provider "azurerm" {
  features {}
}

variable "image_tag" { type = string }

variable "secrets" {
  type      = map(string)
  sensitive = true
}

data "azurerm_user_assigned_identity" "github" {
  name                = "id-sqllm-github"
  resource_group_name = "rg-sqllm"
}

resource "azurerm_role_assignment" "github" {
  scope                = azurerm_resource_group.main.id
  role_definition_name = "Container Apps Contributor"
  principal_id         = data.azurerm_user_assigned_identity.github.principal_id
}

resource "azurerm_resource_group" "main" {
  name     = "rg-sqllm-staging"
  location = "uaenorth"
}

module "demo" {
  source           = "../modules/demo"
  resource_group   = azurerm_resource_group.main
  environment_name = "env-sqllm-staging"
  app_name         = "sqllm-staging"
  image_tag        = var.image_tag
  secrets          = var.secrets
}

output "url" {
  value = module.demo.url
}
