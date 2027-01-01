# Item 8, step 4: the scheduled underlying screener.
#
#   account      options-book-screen: reads the latest robinhood-oauth version (it never
#                refreshes the token; the refresher alone writes it), reads the config bucket,
#                and connects to Cloud SQL as its own IAM database user, which `ob db migrate
#                --server-role <screen_db_user>` grants SELECT and INSERT on the store and
#                nothing else (run by the owner, as for the server's user).
#   job          options-book-screen: the server image running `/ob-screen run --scheduled`.
#                It places no order and calls Robinhood read-only (the allowlist and the
#                scanner path).
#   trigger      Cloud Scheduler, every weekday at 11:00 America/New_York, as
#                options-book-screen-scheduler, which can run that one job and nothing else.
#                Cron can't say "4th Friday", so the job itself exits unless it is on or after
#                the month's 4th Friday and no complete scheduled run has an as-of this month;
#                a failed run (every quote from another session, as on a holiday) is retried
#                the next weekday.
#
# Cloud Scheduler's free allowance is 3 jobs a month per billing account; this is the
# project's second (the credential refresh is the first).

locals {
  # Cloud SQL names a service account's IAM database user without this suffix.
  screen_db_user = trimsuffix(google_service_account.screen.email, ".gserviceaccount.com")
}

resource "google_service_account" "screen" {
  depends_on   = [google_project_service.apis]
  account_id   = "options-book-screen"
  display_name = "${var.name_prefix} scheduled screener (read-only Robinhood, SELECT and INSERT store)"
}

resource "google_secret_manager_secret_iam_member" "screen_reads_robinhood" {
  secret_id = google_secret_manager_secret.cred["robinhood-oauth"].id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.screen.email}"
}

resource "google_storage_bucket_iam_member" "screen_config_reader" {
  count  = var.config_bucket == "" ? 0 : 1
  bucket = google_storage_bucket.config[0].name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.screen.email}"
}

resource "google_project_iam_member" "screen_cloudsql" {
  for_each = toset(["roles/cloudsql.client", "roles/cloudsql.instanceUser"])
  project  = var.project_id
  role     = each.value
  member   = "serviceAccount:${google_service_account.screen.email}"
}

resource "google_sql_user" "screen" {
  instance = google_sql_database_instance.main.name
  name     = local.screen_db_user
  type     = "CLOUD_IAM_SERVICE_ACCOUNT"
}

resource "google_cloud_run_v2_job" "screen" {
  name                = "options-book-screen"
  location            = var.region
  deletion_protection = false
  template {
    task_count = 1
    template {
      service_account = google_service_account.screen.email
      # A failed run exits 1 and is retried by the next weekday's trigger, not at once: a
      # retry minutes later would read the same closed market.
      max_retries = 0
      # 12/28: three symbols took 13 s of pulls; the seed screen has 16 static symbols plus the
      # book's, so a full run is a few minutes at most.
      timeout = "900s"
      containers {
        image   = var.image
        command = ["/ob-screen"]
        args    = ["run", "--scheduled", "--screen", "ira-wheel"]
        env {
          name  = "CLOUDSQL_DATABASE"
          value = var.cloudsql_database
        }
        env {
          name  = "CLOUDSQL_INSTANCE"
          value = google_sql_database_instance.main.connection_name
        }
        env {
          name  = "CLOUDSQL_USER"
          value = local.screen_db_user
        }
        env {
          name  = "CONFIG_BUCKET"
          value = var.config_bucket
        }
        env {
          name  = "PROJECT_ID"
          value = var.project_id
        }
        env {
          name  = "STORE"
          value = "cloudsql"
        }
        resources {
          # Jobs run in the gen2 environment, which needs at least 512Mi with a full CPU.
          limits = { cpu = "1", memory = "512Mi" }
        }
      }
    }
  }
  lifecycle {
    precondition {
      condition     = var.config_bucket != ""
      error_message = "The screen job reads its screen, book and rules from the config bucket: set config_bucket."
    }
  }
  depends_on = [
    google_project_service.apis,
    google_secret_manager_secret_iam_member.screen_reads_robinhood,
    google_storage_bucket_iam_member.screen_config_reader,
    google_project_iam_member.screen_cloudsql,
    google_sql_user.screen,
  ]
}

resource "google_service_account" "screen_scheduler" {
  depends_on   = [google_project_service.apis]
  account_id   = "options-book-screen-scheduler"
  display_name = "${var.name_prefix}: runs the screen job"
}

resource "google_cloud_run_v2_job_iam_member" "scheduler_runs_screen" {
  name     = google_cloud_run_v2_job.screen.name
  location = var.region
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.screen_scheduler.email}"
}

resource "google_cloud_scheduler_job" "screen_weekdays" {
  name      = "options-book-screen-weekdays"
  region    = var.region
  schedule  = "0 11 * * 1-5"
  time_zone = "America/New_York"
  http_target {
    http_method = "POST"
    uri         = "https://run.googleapis.com/v2/projects/${var.project_id}/locations/${var.region}/jobs/${google_cloud_run_v2_job.screen.name}:run"
    oauth_token {
      service_account_email = google_service_account.screen_scheduler.email
    }
  }
  depends_on = [google_project_service.cred_apis, google_cloud_run_v2_job_iam_member.scheduler_runs_screen]
}

output "screen_db_user" {
  description = "The screen job's IAM database user: grant it with `ob db migrate --server-role <this>`."
  value       = local.screen_db_user
}
