import {
  to = azapi_resource.environment
  id = "${local.group_id}/providers/Microsoft.App/managedEnvironments/env-sqllm?api-version=2026-07-01"
}

resource "azapi_resource" "environment" {
  type      = "Microsoft.App/managedEnvironments@2026-07-01"
  name      = "env-sqllm"
  parent_id = azurerm_resource_group.main.id
  location  = azurerm_resource_group.main.location

  body = {
    properties = {
      environmentMode = "Express"
    }
  }
  lifecycle {
    prevent_destroy = true
  }
}

import {
  to = azurerm_container_app.demo
  id = "${local.group_id}/providers/Microsoft.App/containerApps/sqllm-demo"
}

resource "azurerm_container_app" "demo" {
  name                         = "sqllm-demo"
  resource_group_name          = azurerm_resource_group.main.name
  container_app_environment_id = azapi_resource.environment.id
  revision_mode                = "Single"
  workload_profile_name        = "Consumption"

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
      name   = "sqllm-demo"
      image  = "ghcr.io/srabanmondal/sqllm:latest"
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
