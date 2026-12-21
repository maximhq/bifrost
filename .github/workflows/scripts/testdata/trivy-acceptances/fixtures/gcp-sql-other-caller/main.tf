# A Cloud SQL instance outside the Bifrost module with a public address and no
# SSL enforcement. Its findings must still be reported.
resource "google_sql_database_instance" "other" {
  name             = "other"
  region           = "us-central1"
  database_version = "POSTGRES_16"

  settings {
    tier = "db-custom-1-3840"

    ip_configuration {
      ipv4_enabled = true
    }
  }
}
