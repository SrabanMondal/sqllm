resource "azapi_resource" "environment" {
  type      = "Microsoft.App/managedEnvironments@2026-07-01"
  name      = var.environment_name
  parent_id = var.resource_group.id
  location  = var.resource_group.location

  body = {
    properties = {
      environmentMode = "Express"
      appLogsConfiguration = {
        destination = "log-analytics"
        logAnalyticsConfiguration = {
          customerId = azurerm_log_analytics_workspace.logs.workspace_id
        }
      }
    }
  }
  sensitive_body = {
    properties = {
      appLogsConfiguration = {
        logAnalyticsConfiguration = {
          sharedKey = azurerm_log_analytics_workspace.logs.primary_shared_key
        }
      }
    }
  }
  lifecycle {
    prevent_destroy = true
  }
}

resource "azurerm_log_analytics_workspace" "logs" {
  name                = "log-${var.app_name}"
  resource_group_name = var.resource_group.name
  location            = var.resource_group.location
  sku                 = "PerGB2018"
  retention_in_days   = 30
  daily_quota_gb      = 0.1
}

resource "azurerm_container_app" "demo" {
  name                         = var.app_name
  resource_group_name          = var.resource_group.name
  container_app_environment_id = azapi_resource.environment.id
  revision_mode                = "Single"
  workload_profile_name        = "Consumption"

  dynamic "secret" {
    for_each = nonsensitive(toset(keys(var.secrets)))
    content {
      name  = secret.value
      value = var.secrets[secret.value]
    }
  }

  ingress {
    external_enabled = true
    target_port      = 8080
    transport        = "http"

    traffic_weight {
      latest_revision = true
      percentage      = 100
    }
  }

  template {
    min_replicas = 0
    max_replicas = 1

    container {
      name   = var.app_name
      image  = "ghcr.io/srabanmondal/sqllm:${var.image_tag}"
      cpu    = 0.25
      memory = "0.5Gi"

      env {
        name        = "GEMINI_API_KEY"
        secret_name = "gemini-api-key"
      }
      env {
        name        = "DEMO_READER_URL"
        secret_name = "database-url"
      }
      env {
        name        = "OPENROUTER_API_KEY"
        secret_name = "openrouter-api-key"
      }
      env {
        name        = "NVIDIA_API_KEY"
        secret_name = "nvidia-api-key"
      }

      liveness_probe {
        transport               = "HTTP"
        path                    = "/api/info"
        port                    = 8080
        initial_delay           = 5
        interval_seconds        = 30
        failure_count_threshold = 3
      }
    }

    http_scale_rule {
      name                = "http-scaler"
      concurrent_requests = "10"
    }
  }

  lifecycle {
    prevent_destroy = true
    ignore_changes = [
      secret,
      template[0].container[0].image,
      ingress[0].traffic_weight,
      template[0].cooldown_period_in_seconds,
      template[0].polling_interval_in_seconds,
      template[0].container[0].liveness_probe[0].timeout,
      template[0].container[0].liveness_probe[0].transport,
    ]
  }
}
