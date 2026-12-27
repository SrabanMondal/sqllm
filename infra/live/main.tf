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
    key                  = "sqllm-demo.tfstate"
    use_azuread_auth     = true
  }
}

provider "azurerm" {
  features {}
}

import {
  to = azurerm_resource_group.main
  id = "/subscriptions/${var.subscription_id}/resourceGroups/rg-sqllm"
}

variable "subscription_id" {
  type = string
}

resource "azurerm_resource_group" "main" {
  name     = "rg-sqllm"
  location = "uaenorth"
  lifecycle {
    prevent_destroy = true
  }
}
