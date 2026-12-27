locals {
  group_id    = "/subscriptions/${var.subscription_id}/resourceGroups/rg-sqllm"
  identity_id = "${local.group_id}/providers/Microsoft.ManagedIdentity/userAssignedIdentities/id-sqllm-github"
}

import {
  to = azurerm_user_assigned_identity.github
  id = local.identity_id
}

import {
  to = azurerm_federated_identity_credential.github_main
  id = "${local.identity_id}/federatedIdentityCredentials/github-main"
}

import {
  to = azurerm_role_assignment.github
  id = "${local.group_id}/providers/Microsoft.Authorization/roleAssignments/1f14f288-bced-4bc2-83d6-bae7af5e223b"
}

resource "azurerm_user_assigned_identity" "github" {
  name                = "id-sqllm-github"
  resource_group_name = azurerm_resource_group.main.name
  location            = azurerm_resource_group.main.location
}

resource "azurerm_federated_identity_credential" "github_main" {
  name                      = "github-main"
  user_assigned_identity_id = azurerm_user_assigned_identity.github.id
  issuer                    = "https://token.actions.githubusercontent.com"
  audience                  = ["api://AzureADTokenExchange"]
  subject                   = "repo:SrabanMondal/sqllm:ref:refs/heads/main"
}

resource "azurerm_federated_identity_credential" "github_live" {
  name                      = "github-live"
  user_assigned_identity_id = azurerm_user_assigned_identity.github.id
  issuer                    = "https://token.actions.githubusercontent.com"
  audience                  = ["api://AzureADTokenExchange"]
  subject                   = "repo:SrabanMondal/sqllm:environment:live"
}

resource "azurerm_role_assignment" "github" {
  scope                = azurerm_resource_group.main.id
  role_definition_name = "Container Apps Contributor"
  principal_id         = azurerm_user_assigned_identity.github.principal_id
}
