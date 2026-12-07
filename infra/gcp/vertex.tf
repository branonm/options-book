# Vertex AI text embeddings for the retrieval index (item 7; Branon, 2026-12-06).
# The API itself is enabled with the others in main.tf (local.apis).
#
# roles/aiplatform.user lets a caller use Vertex models. Two callers:
#   - the owner, whose `ob rag rebuild` embeds the corpus. Billed to this project.
#   - the server's service account, for `search` to embed each question (decision 3:
#     with a per-call timeout and a full-text fallback). Until `search` exists this
#     grant is unused; it is here so the apply happens once.
# Neither grant reaches Cloud SQL, the store or a broker.

resource "google_project_iam_member" "owner_vertex" {
  project = var.project_id
  role    = "roles/aiplatform.user"
  member  = "user:${var.allowed_email}"

  depends_on = [google_project_service.apis]
}

resource "google_project_iam_member" "server_vertex" {
  project = var.project_id
  role    = "roles/aiplatform.user"
  member  = "serviceAccount:${google_service_account.mcp.email}"

  depends_on = [google_project_service.apis]
}
