# =============================================================================
# Plans of terraform/examples/gcp-cloud-run-postgres that
# tests/nested_plan.test.sh checks against tests/nested_plan.expect: with the
# defaults the service stays public as before (allUsers invoker, all
# ingress), and the Cloud Run access inputs reach the service.
# =============================================================================

mock_provider "google" {}
mock_provider "kubernetes" {}
mock_provider "random" {}

variables {
  project_id = "test-project"
}

run "example_cloud_run_defaults_stay_public" {
  command = plan
}

run "example_cloud_run_access_inputs_reach_the_service" {
  command = plan
  variables {
    cloud_run_allow_unauthenticated = false
    cloud_run_ingress               = "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER"
    cloud_run_invoker_members       = ["serviceAccount:caller@test-project.iam.gserviceaccount.com"]
  }
}
