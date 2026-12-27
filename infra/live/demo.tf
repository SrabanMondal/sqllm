module "demo" {
  source           = "../modules/demo"
  resource_group   = azurerm_resource_group.main
  environment_name = "env-sqllm"
  app_name         = "sqllm-demo"
  image_tag        = "latest"
}

moved {
  from = azapi_resource.environment
  to   = module.demo.azapi_resource.environment
}

moved {
  from = azurerm_container_app.demo
  to   = module.demo.azurerm_container_app.demo
}
