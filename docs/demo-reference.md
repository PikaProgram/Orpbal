# Orpbal — Milestone 2 Demo Reference

Dokumen referensi implementasi untuk demo Milestone 2. Setiap bagian menjelaskan **apa** yang diimplementasikan, **bagaimana** cara kerjanya, dan **di mana** kodenya berada (file + line number).

---

## 1. Arsitektur Umum

### 1.1 Komponen Utama

| Komponen | Peran | File Utama |
|:---|:---|:---|
| **API Server** | REST API Gin + oapi-codegen, autentikasi, RBAC, workflow migration | `apps/server/cmd/server/main.go` |
| **Worker** | Proses terpisah yang claim job dari queue dan eksekusi SQL | `apps/server/cmd/worker/main.go` |
| **Queue** | Job queue di PostgreSQL (SKIP LOCKED + advisory lock) | `apps/server/internal/queue/queue.go` |
| **Workflow Service** | State machine migration (draft→review→approval→queue→execute) | `apps/server/internal/service/migration.go` |
| **Handler** | HTTP handlers untuk endpoint M2 | `apps/server/internal/handler/migration2_handler.go` |
| **Target DB Manager** | Koneksi ke database target (PostgreSQL) | `apps/server/internal/target/target.go`, `postgres.go` |
| **SPA Frontend** | React 19 + Vite + React Router 7 | `apps/web/src/` |
| **Observability** | Structured logging, OTel tracing, Prometheus metrics | `apps/server/internal/observability/`, `internal/tracing/` |

### 1.2 Alur Asynchronous Migration

```mermaid
flowchart LR
  A[Draft] -->|submit| P[Pending Review]
  P -->|semua leader approve| Q[Queued]
  P -->|reject| A
  Q -->|worker: SKIP LOCKED + advisory lock| R[Running]
  R --> S[Success]
  R --> F[Failed / retry]
  R --> Part[Partial - batch]
  Part -->|resume| R
  S -->|rollback| RB[Rollback]
  RB -->|forward| FW[Forward]
```

**File**: `apps/server/internal/service/migration.go` (state machine), `apps/server/internal/queue/queue.go` (queue protocol), `apps/server/internal/worker/worker.go` (eksekusi).

### 1.3 Docker Compose Services

**File**: `docker-compose.yml`

| Service | Port | Peran |
|:---|:---|:---|
| `web` | 3000 | nginx serving SPA + proxy `/api` ke backend |
| `app` | 8080 | Go API server + `/metrics` Prometheus |
| `worker` | 9090 | Go worker binary + `/metrics` Prometheus |
| `db` | 5432 | Platform PostgreSQL (ent schema) |
| `db-user` | 5433 | Sample target PostgreSQL |
| `otel-collector` | 4317/4318/8889 | OTLP receiver → Loki + Tempo |
| `loki` | 3100 | Log backend |
| `tempo` | 3200 | Trace backend |
| `prometheus` | 9091 | Metrics scrape |
| `grafana` | 3001 | Dashboard (admin/admin) |

---

## 2. Autentikasi & Sesi

### 2.1 Login

**Apa**: Verifikasi kredensial + buat sesi baru + cookie `orpbal_session` (httpOnly).

**Bagaimana**:
1. `POST /api/auth/login` → `auth.Service.Login()` → Argon2id verify → buat row `sessions` → set cookie.
2. Timing-safe login: dummy hash comparison untuk cegah timing attack.
3. Cookie: `orpbal_session` (httpOnly, Secure di production, SameSite=Lax).

**Di mana**:
- Handler: `apps/server/internal/handler/` (auth handlers)
- Service: `apps/server/internal/auth/service.go` → `Login()` (line ~55-80)
- Middleware: `apps/server/internal/auth/middleware.go` → `Authenticate()` (line 19-66)
- Cookie: `apps/server/internal/auth/cookie.go`
- Password hashing: `apps/server/internal/security/password/password.go` (Argon2id)
- Token hashing: `apps/server/internal/security/token/token.go` (SHA-256)

### 2.2 Sesi & Rotasi Token

**Aapa**: Idle timeout 30 menit, absolute expiry 8 jam, rotasi token 15 menit, grace period 30 detik.

**Bagaimana**:
- `Authenticate()` middleware memvalidasi sesi setiap request.
- Rotasi otomatis: `token_hash` → `previous_token_hash` dengan `previous_valid_until` = now + 30s.
- Rotasi memicu `Set-Cookie` baru ke client.

**Di mana**:
- Policy: `apps/server/internal/security/session/policy.go`
- Service: `apps/server/internal/auth/service.go` → `Authenticate()` (line ~85-130)
- Session schema: `apps/server/ent/schema/session.go` (fields: `token_hash`, `previous_token_hash`, `previous_valid_until`, `csrf_hash`, `last_seen_at`, `rotated_at`, `idle_expires_at`, `absolute_expires_at`)

### 2.3 CSRF

**Apa**: Token CSRF per sesi untuk semua state-changing request (POST/PATCH/DELETE).

**Bagaimana**:
- `csrf_hash` disimpan di row `sessions`.
- Client mengirim token di header `X-CSRF-Token`.
- Middleware memvalidasi dengan constant-time comparison.

**Di mana**:
- Manager: `apps/server/internal/security/csrf/csrf.go`
- Middleware: `apps/server/internal/auth/middleware.go` → `csrfValid()` (line ~80-90)
- Frontend: `apps/web/src/lib/api.ts` → `api()` function mengirim `X-CSRF-Token`

### 2.4 Bootstrap Admin

**Apa**: Membuat admin pertama dari env vars jika belum ada.

**Bagaimana**:
- `ORPBAL_BOOTSTRAP_ADMIN_USERNAME` + `ORPBAL_BOOTSTRAP_ADMIN_PASSWORD` → hash → insert `platform_users`.

**Di mana**: `apps/server/internal/bootstrap/admin.go` → `EnsureAdmin()` (line 10-49)

### 2.5 Platform Admin

**Apa**: Role `is_platform_admin` untuk akses `/api/admin/*`.

**Bagaimana**: `RequirePlatformAdmin()` middleware menolak non-admin.

**Di mana**: `apps/server/internal/auth/middleware.go` → `RequirePlatformAdmin()` (line 71-80)

---

## 3. Access Control (RBAC)

### 3.1 Model

- **Group** → punya **memberships** (user + role: `member`/`leader`).
- **DatabaseGrant** → group ↔ connection + `access_level` (`view_only`/`view_edit`).
- **Effective access** = `max(grant_1, grant_2, ...)` untuk semua group yang dianggotai user.

**Di mana**:
- `apps/server/internal/access/access.go`:
  - `ForConnection()` (line ~40-70) → hitung effective access user ke satu connection.
  - `ForUser()` (line ~72-100) → list semua connection yang bisa diakses.
  - `Max()` (line ~32-39) → ambil level tertinggi.
- Schemas:
  - `apps/server/ent/schema/group.go`
  - `apps/server/ent/schema/group_membership.go` (role enum: `member`/`leader`)
  - `apps/server/ent/schema/database_grant.go` (access_level enum: `view_only`/`view_edit`)

### 3.2 Leader Gating

**Apa**: Approval migration harus diputuskan oleh leader setiap group yang punya grant.

**Bagaimana**:
1. Saat submit/rollback/forward → `CreateExecutionWithApprovals()` membuat approval row per group.
2. `leaderOf()` cari user dengan `role=leader` di group tersebut.
3. Jika ada group tanpa leader → return `ErrNoLeaderGroup`.
4. Saat `Approve()` → verifikasi caller adalah leader group tersebut.

**Di mana**: `apps/server/internal/service/migration.go`:
- `CreateExecutionWithApprovals()` (line ~216-262)
- `leaderOf()` (line ~264-278)
- `Approve()` (line ~498-568) → `leaderOf()` check di line ~510
- `Reject()` (line ~570-618) → `leaderOf()` check di line ~582

---

## 4. Workflow Migration & Approval

### 4.1 State Machine

**States**: `draft` → `pending_review` → `approved` → `queued` → `running` → `success` / `failed` / `partial` / `cancelled`

**Di mana**: Field `status` di `apps/server/ent/schema/migration.go` (line 30) dan `apps/server/ent/schema/migration_execution.go` (line 24).

### 4.2 Create Migration (Draft)

**Apa**: User membuat draft migration dengan SQL up/down, irreversible flag, atau batch config.

**Bagaimana**:
1. `POST /api/databases/{id}/migrations` → `service.CreateMigration()`.
2. Validasi: `sql_up` wajib, irreversible butuh reason, batch config harus lengkap.
3. Version number = max(version) + 1 per connection (di dalam transaction).

**Di mana**:
- Handler: `apps/server/internal/handler/migration2_handler.go` → `CreateMigration()` (line 68-80)
- Service: `apps/server/internal/service/migration.go` → `CreateMigration()` (line 97-152)
- Validation: `ValidateWrite()` (line 36-74)
- Schema: `apps/server/ent/schema/migration.go` (fields: `sql_up`, `sql_down`, `irreversible`, `irreversible_reason`, `batch_size`, `cursor_column`, `batch_table`, `min_id`, `max_id`, `template`)

### 4.3 Submit for Review

**Apa**: Draft → pending_review + buat execution row + approval rows per group.

**Bagaimana**:
1. `POST /api/databases/{id}/migrations/{mId}/submit` → `service.Submit()`.
2. Cek status harus `draft`.
3. Dalam transaction: buat `migration_executions` (kind=`up`, status=`pending_review`) + hapus approval lama + buat approval baru per group + update migration status.

**Di mana**:
- Handler: `migration2_handler.go` → `SubmitMigration()` (line 110-118)
- Service: `migration.go` → `Submit()` (line 280-308)
- `CreateExecutionWithApprovals()` (line 216-262) → reusable oleh submit/rollback/forward/rebatch

### 4.4 Approve / Reject

**Apa**: Leader setiap group approve atau reject migration.

**Bagaimana**:

**Approve** (`POST /api/approvals/{id}/approve`):
1. Verifikasi caller = leader group approval tersebut.
2. Update approval status → `approved`.
3. Jika semua approval sudah decided → migration → `queued`, execution → `queued`, buat `migration_jobs` row.
4. Jika masih ada pending → migration tetap `pending_review`.

**Reject** (`POST /api/approvals/{id}/reject`):
1. Verifikasi caller = leader.
2. Update approval → `rejected` + comment.
3. Hapus execution (belum pernah jalan).
4. Migration → `draft` (bisa diedit lagi).

**Di mana**:
- Handler: `migration2_handler.go` → `ApproveMigration()` (line 256-272), `RejectMigration()` (line 274-290)
- Service: `migration.go` → `Approve()` (line 498-568), `Reject()` (line 570-618)

### 4.5 Job Creation

**Apa**: Saat approval terakhir masuk, buat `migration_jobs` row dengan `traceparent` dari API span.

**Bagaimana**:
1. Dalam transaction `Approve()`: `SetTraceparent(tracing.W3CTraceparent(ctx))`.
2. Job status = `queued`.

**Di mana**: `migration.go` → `Approve()` (line ~548-558)

---

## 5. Rollback & Forward

### 5.1 Rollback

**Apa**: Membatalkan migration yang sudah berhasil di-commit menggunakan SQL down asli.

**Bagaimana**:
1. `POST /api/databases/{id}/migrations/{mId}/rollback` → `service.RequestRollback()`.
2. Cek: migration tidak irreversible, punya `sql_down`.
3. Cek: migration adalah yang **terakhir masih aktif** (`latestActive()`).
4. Cek: ada execution aktif (`activeExecution()`).
5. Buat execution baru (kind=`rollback`) dengan `reverted_execution_id` = execution yang dibatalkan.
6. Setelah approval → worker menjalankan `sql_down` asli dari migration.

**Di mana**:
- Handler: `migration2_handler.go` → `RequestRollback()` (line 120-130)
- Service: `migration.go`:
  - `RequestRollback()` (line 310-348)
  - `latestActive()` (line 350-370) → cek ada migration versi lebih tinggi yang masih applied
  - `activeExecution()` (line 372-400) → find execution yang belum di-rollback
- Worker: `apps/server/internal/worker/worker.go` → `execute()` (line ~180-208) → `KindRollback` → `runNonBatch()` dengan `mig.SQLDown`

### 5.2 Forward

**Apa**: Menjalankan kembali SQL up setelah rollback, atau retry yang gagal.

**Bagaimana**:
1. `POST /api/databases/{id}/migrations/{mId}/forward` → `service.RequestForward()`.
2. `forwardKind()` menentukan kind:
   - Jika migration `failed`/`partial` → kind = `retry`.
   - Jika last execution adalah `rollback` success → kind = `forward`.
   - Selain itu → conflict.

**Di mana**:
- Handler: `migration2_handler.go` → `RequestForward()` (line 132-142)
- Service: `migration.go` → `RequestForward()` (line 402-428), `forwardKind()` (line 430-456)

### 5.3 Hide Rollback Filter

**Apa**: Checkbox "Hide rollback" menyembunyikan pasangan execution yang dibatalkan + rollback sukses yang membatalkannya.

**Bagaimana**:
1. `hiddenByRollback()` mengumpulkan execution ID yang di-rollback + rollback ID-nya.
2. Failed attempts **tidak pernah** disembunyikan.
3. Filter murni view-level, tidak menghapus data.

**Contoh**: `A [E1] B [E2] B (rollback E2) [E3] B (forward) [E4] C [E5]` → Hide: `A [E1] B [E4] C [E5]`

**Di mana**:
- `migration2_handler.go` → `ListMigrations()` (line 22-46) → `hiddenByRollback()` (line 50-66)
- `toAPIMigration()` (line 396-434) → skip execution jika `hideRollback && hidden[e.ID]`
- Frontend: `apps/web/src/pages/MigrationsPage.tsx` → checkbox "Hide rollback" → `listMigrations(connectionId, { hideRollback })`

---

## 6. Asynchronous Processing (Queue + Worker)

### 6.1 Queue Protocol

**Apa**: Job queue di PostgreSQL dengan SKIP LOCKED claiming, advisory lock per connection, heartbeat, checkpoint, retry.

**Di mana**: `apps/server/internal/queue/queue.go`

| Method | Line | Fungsi |
|:---|:---|:---|
| `Claim()` | 78-153 | `FOR UPDATE SKIP LOCKED` + `pg_try_advisory_lock` per connection |
| `Heartbeat()` | 154-166 | Refresh `heartbeat_at` setiap 5s |
| `Checkpoint()` | 168-180 | Simpan `batch_cursor`, `batches_done`, `rows_done` |
| `FinishSuccess()` | 182-196 | Set job `success` |
| `FinishFailed()` | 210-266 | Set job `failed` atau `queued` (retry) |
| `RequestCancel()` | 268-282 | `queued`→`cancelled`, `running`→`cancelling` |
| `IsCancelled()` | 284-298 | Cek apakah job `cancelling` |
| `isTransient()` | 200-206 | Regex `40XXX`/`08XXX`/`57XXX` = transient |

**Key design decisions**:
- **Advisory lock**: `pg_try_advisory_lock(hashtext('orpbal:conn:' || connection_id))` → satu connection hanya satu worker.
- **Stale claim recovery**: `heartbeat_at < now() - lockTTL` (30s) → job bisa di-claim ulang.
- **Transient retry**: max 3 attempts, error class `40XXX` (deadlock), `08XXX` (connection), `57XXX` (operator).
- **Checkpoint guarded**: hanya worker yang `locked_by` = worker ID bisa update.

### 6.2 Worker

**Apa**: Proses terpisah yang claim job dan eksekusi SQL.

**Di mana**: `apps/server/internal/worker/worker.go`

| Method | Line | Fungsi |
|:---|:---|:---|
| `Run()` | 54-74 | Poll loop: claim → run → sleep |
| `run()` | 76-146 | Load execution + migration → open target → start heartbeat → execute |
| `heartbeat()` | 148-166 | Refresh lease setiap 5s |
| `execute()` | 180-208 | Dispatch per kind: up/forward/retry → batch atau non-batch; rollback → non-batch; batch_revert → batch |
| `runNonBatch()` | 210-266 | Eksekusi satu statement + before/after snapshot |
| `runBatch()` | 268-376 | Cursor-based batching + per-batch checkpoint |
| `stopBatch()` | 378-402 | Terminal state: cancelled/partial |
| `probeUpper()` | 416-438 | `SELECT COALESCE(MAX(id), max+1) FROM (... LIMIT batch_size)` |
| `captureSnapshot()` | 452-466 | Introspect schema → save JSON blob |

**Key design decisions**:
- **Sequential**: satu job per worker process; parallelism = lebih banyak worker.
- **Batch cursor**: `WHERE cursor > last AND cursor <= upper ORDER BY cursor ASC LIMIT batch_size` → upper bound dari probe.
- **Checkpoint AFTER commit**: cross-DB 2PC ditolak; crash window = satu batch idempoten diulang.
- **Rollback pakai SQL asli**: `mig.SQLDown` (immutable), bukan request-supplied.
- **Snapshot before/after**: `IntrospectSchema()` → JSON → `schema_snapshots` table.

### 6.3 Batch Migration

**Apa**: Migration data besar diproses per batch dengan cursor.

**Bagaimana**:
1. Migration punya config: `batch_size`, `cursor_column`, `batch_table`, `template` (dengan placeholder `{{last_id}}`, `{{upper_id}}`, `{{batch_size}}`, `{{min_id}}`, `{{max_id}}`).
2. Worker probe upper bound → render template → `ExecuteArgs()` (satu transaction per batch).
3. Setelah commit → checkpoint ke platform DB → lanjut batch berikutnya.
4. Jika cancel → `stopBatch()` → `partial` (jika ada batch committed) atau `cancelled`.

**Di mana**:
- Schema: `apps/server/ent/schema/migration.go` (fields: `batch_size`, `cursor_column`, `batch_table`, `min_id`, `max_id`, `template`)
- Worker: `worker.go` → `runBatch()` (line 268-376)
- Probe: `worker.go` → `probeUpper()` (line 416-438)
- Template rendering: `worker.go` → `render()` closure (line ~248-258)

### 6.4 Batch Revert (Compensation)

**Apa**: Membatalkan batch yang sudah committed menggunakan SQL down (kompensasi per batch).

**Bagaimana**:
1. `POST /api/databases/{id}/migrations/{mId}/revert-batches` → `service.RequestBatchRevert()`.
2. Validasi: execution harus `partial` + kind `up`.
3. Buat execution baru (kind=`batch_revert`) dengan `sql_down_executed` = compensation SQL.
4. Worker jalankan `batch_revert` sebagai batch migration.

**Di mana**:
- Handler: `migration2_handler.go` → `RequestBatchRevert()` (line 144-154)
- Service: `migration.go` → `RequestBatchRevert()` (line 458-496)
- Worker: `worker.go` → `execute()` (line ~196-206) → `KindBatchRevert` → `runBatch()` dengan `exec.SQLDownExecuted`

---

## 7. Activity Logging & Tracing

### 7.1 Structured Logging (zerolog)

**Apa**: JSON log ke stdout/stderr dengan atribut: waktu, level, event, actor, database, status, ID korelasi.

**Bagaimana**:
- `LOG_LEVEL=production` → JSON; selain itu console writer.
- `LogWriter` mirror setiap baris ke OTel Collector (jika OTLP endpoint dikonfigurasi).
- `scrubText()` redact credential/DSN/token/cookie.

**Di mana**:
- `apps/server/internal/observability/log.go`:
  - `LogWriter` struct (line ~40-50)
  - `JSONLogs()` (line ~58-64)
  - `scrubText()` (line ~66-70)
  - `Write()` (line ~72-90) → parse JSON → redact → emit ke OTLP
- Worker log: `worker.go` → `run()` (line 76-146) → `tracing.TraceLogger(r.logger, ctx)`

### 7.2 OpenTelemetry Tracing

**Apa**: Trace API → queue → worker → lock → batch/query database.

**Bagaimana**:
1. `HTTPMiddleware()` buat span per request, extract incoming `traceparent`.
2. `TraceparentOf(ctx)` → W3C traceparent string → disimpan di `migration_jobs.traceparent`.
3. Worker resume trace dari `job.Traceparent`.
4. `TraceLogger()` tambahkan `trace_id`/`span_id` ke setiap log line.
5. Span attributes: `db.system`, `db.operation` (hanya verb, bukan SQL text).

**Di mana**:
- `apps/server/internal/tracing/tracing.go`:
  - `Init()` (line ~30-45) → OTLP exporter atau stdout
  - `StartSpan()` (line ~50-65) → resume dari traceparent
  - `TraceLogger()` (line ~75-85) → logger dengan trace context
  - `TraceparentOf()` / `W3CTraceparent()` (line ~90-110)
- `apps/server/internal/observability/http.go` → `HTTPMiddleware()` (line 15-32)
- `apps/server/internal/target/tracing.go` → `statementSpan()` (line 15-30)

### 7.3 Propagation API → Worker

**Apa**: Traceparent dari API span → job row → worker resume.

**Bagaimana**:
1. `service.Approve()` → `SetTraceparent(tracing.W3CTraceparent(ctx))` → `migration_jobs.traceparent`.
2. `queue.Claim()` → `RETURNING traceparent` → `job.Traceparent`.
3. `worker.run()` → `tracing.StartSpan(ctx, job.Traceparent, "worker.execute")`.

**Di mana**:
- `migration.go` → `Approve()` (line ~550)
- `queue.go` → `Claim()` (line ~78-153) → `tracep` scan
- `worker.go` → `run()` (line 84-85)

---

## 8. Observability (Bonus B2)

### 8.1 Prometheus Metrics

**Apa**: Metrik queue/migration + database connection pool.

**Di mana**: `apps/server/internal/observability/metrics.go`

| Metrik | Label | Sumber |
|:---|:---|:---|
| `orpbal_jobs` | `status` | Query `migration_jobs` saat scrape |
| `orpbal_job_claims_total` | `result` (claimed/contended/empty/error) | `queue.Claim` |
| `orpbal_job_queue_wait_seconds` | - | created_at → claim |
| `orpbal_job_lock_wait_seconds` | - | conn checkout + advisory lock |
| `orpbal_job_retries_total` | - | `queue.FinishFailed` transient |
| `orpbal_job_finishes_total` | `status` | FinishSuccess/FinishFailed/stopBatch |
| `orpbal_migration_duration_seconds` | `kind` | Worker `run()` |
| `orpbal_batches_total`, `orpbal_rows_total`, `orpbal_batch_duration_seconds` | `kind` | Per batch committed |
| `orpbal_db_pool_connections` | `pool`, `state` | `database/sql.DB.Stats()` |
| `orpbal_db_pool_wait_seconds_total` | `pool` | `database/sql.DB.Stats()` |

**Key**: Label tidak pernah memakai user ID, job ID, SQL, DSN, atau session identifier (low cardinality).

**Endpoint**: API `:8080/metrics`, Worker `:9090/metrics`.

### 8.2 OTel Collector → Loki + Tempo

**Apa**: Logs → Loki, Traces → Tempo, dengan redaksi field sensitif.

**Di mana**: `observability/otel-collector-config.yaml`
- Receivers: OTLP gRPC 4317 / HTTP 4318
- Processors: `resource` (service namespace), `attributes/redact` (hapus password/token/cookie/dsn), `batch`
- Exporters: `otlp/tempo` (traces), `loki` (logs), `debug`

### 8.3 Grafana Dashboard

**Apa**: Dashboard menampilkan job per status, queue/lock wait, durasi migration, koneksi DB, retry/batch.

**Di mana**: `observability/grafana/dashboards/orpbal-observability.json`
- Panels: `sum by (status) (orpbal_jobs)`, `histogram_quantile(0.95, ...)`, dll.

---

## 9. Frontend SPA

### 9.1 Routing

**Apa**: React Router 7 dengan lazy loading untuk heavy routes.

**Di mana**: `apps/web/src/App.tsx`
- Routes: `/login`, `/logout`, `/databases`, `/databases/:id`, `/migrations/:id`, `/jobs/:id`, `/approvals`, `/admin/users`, `/admin/groups`, `/admin/databases`, `/admin/grants`
- Guards: `RequireAuth`, `RequireAdmin`, `GuestOnly` (`apps/web/src/auth/guards.tsx`)

### 9.2 Session Management

**Apa**: `SessionProvider` bootstrap session dari `GET /api/auth/session`, expose `csrf_token` untuk semua mutation.

**Di mana**: `apps/web/src/auth/session.tsx` → `SessionProvider()` (line 25-60)

### 9.3 Migrations Page

**Apa**: Authoring form + history list + hide_rollback filter + execution details.

**Di mana**: `apps/web/src/pages/MigrationsPage.tsx`
- Form: `AuthoringForm()` → create/update migration + batch config
- History: `MigrationCard()` → executions + approvals + status badges
- Filter: checkbox "Hide rollback" → `listMigrations(connectionId, { hideRollback })`
- Actions: submit, rollback, forward, revert-batches

### 9.4 Job Detail Page

**Apa**: Polling status job setiap 2 detik, tampilkan progress batch/rows, cancel button.

**Di mana**: `apps/web/src/pages/JobDetailPage.tsx`
- Polling: `useEffect` → `getJob(jobId)` setiap 2s (`setInterval`)
- Progress: `batches_done`, `rows_done`, `batch_cursor`
- Cancel: `cancelJob(jobId, csrf)`

### 9.5 Approvals Page

**Apa**: Inbox leader untuk approve/reject migration.

**Di mana**: `apps/web/src/pages/ApprovalsPage.tsx`
- List: `listApprovals("pending")` → hanya approval yang belum decided
- Actions: `approveApproval(id, csrf)`, `rejectApproval(id, csrf, comment)`

### 9.6 Database Detail Page

**Apa**: Tabs: Schema Visualizer, Tables, Table Editor, SQL Editor.

**Di mana**: `apps/web/src/pages/databases/[id].tsx`
- Tabs: `TABS` array (line 24-29)
- Lazy: `SchemaGraph`, `SqlEditor` di-load saat tab aktif

### 9.7 Admin Pages

| Page | File | Fungsi |
|:---|:---|:---|
| Users | `apps/web/src/pages/admin/users.tsx` | CRUD user + reset password |
| Groups | `apps/web/src/pages/admin/groups.tsx` | CRUD group + manage members |
| Connections | `apps/web/src/pages/admin/databases.tsx` | CRUD connection + test |
| Grants | `apps/web/src/pages/admin/grants.tsx` | Matrix group × connection × access_level |

---

## 10. API Endpoints (M2)

**File**: `apps/server/api/openapi.yaml` (2081 baris)

### 10.1 Migration Workflow

| Endpoint | Method | Handler | Service |
|:---|:---|:---|:---|
| `/databases/{id}/migrations` | GET | `ListMigrations()` | - |
| `/databases/{id}/migrations` | POST | `CreateMigration()` | `service.CreateMigration()` |
| `/databases/{id}/migrations/{mId}` | PATCH | `UpdateMigration()` | `service.UpdateMigration()` |
| `/databases/{id}/migrations/{mId}` | DELETE | `DeleteMigration()` | `service.DeleteMigration()` |
| `/databases/{id}/migrations/{mId}/submit` | POST | `SubmitMigration()` | `service.Submit()` |
| `/databases/{id}/migrations/{mId}/rollback` | POST | `RequestRollback()` | `service.RequestRollback()` |
| `/databases/{id}/migrations/{mId}/forward` | POST | `RequestForward()` | `service.RequestForward()` |
| `/databases/{id}/migrations/{mId}/revert-batches` | POST | `RequestBatchRevert()` | `service.RequestBatchRevert()` |

### 10.2 Approvals

| Endpoint | Method | Handler | Service |
|:---|:---|:---|:---|
| `/approvals` | GET | `ListMyApprovals()` | `service.MyApprovals()` |
| `/approvals/{id}/approve` | POST | `ApproveMigration()` | `service.Approve()` |
| `/approvals/{id}/reject` | POST | `RejectMigration()` | `service.Reject()` |

### 10.3 Jobs

| Endpoint | Method | Handler | Service |
|:---|:---|:---|:---|
| `/jobs/{id}` | GET | `GetJob()` | `service.GetJob()` |
| `/jobs/{id}/cancel` | POST | `CancelJob()` | `service.CancelJob()` |

---

## 11. Data Model (Ent Schema)

### 11.1 Core Entities

| Entity | File | Key Fields |
|:---|:---|:---|
| `Migration` | `apps/server/ent/schema/migration.go` | `connection_id`, `version`, `sql_up`, `sql_down`, `irreversible`, `status`, `batch_size`, `cursor_column`, `batch_table`, `template` |
| `MigrationExecution` | `apps/server/ent/schema/migration_execution.go` | `migration_id`, `kind` (up/rollback/forward/retry/batch_revert), `status`, `sql_executed`, `sql_down_executed`, `reverted_execution_id`, `batch_cursor`, `batches_done`, `rows_done` |
| `MigrationJob` | `apps/server/ent/schema/migration_job.go` | `execution_id`, `status` (queued/running/success/failed/cancelled/cancelling/partial), `attempts`, `traceparent`, `locked_by`, `heartbeat_at`, `batch_cursor` |
| `MigrationApproval` | `apps/server/ent/schema/migration_approval.go` | `migration_id`, `group_id`, `leader_id`, `status` (pending/approved/rejected), `decided_by_id`, `comment` |
| `SchemaSnapshot` | `apps/server/ent/schema/schema_snapshot.go` | `migration_id`, `execution_id`, `phase` (before/after), `json` |

### 11.2 Supporting Entities

| Entity | File | Key Fields |
|:---|:---|:---|
| `PlatformUser` | `apps/server/ent/schema/platform_user.go` | `username`, `password_hash`, `is_platform_admin`, `is_active` |
| `Session` | `apps/server/ent/schema/session.go` | `user_id`, `token_hash`, `csrf_hash`, `last_seen_at`, `idle_expires_at`, `absolute_expires_at` |
| `Group` | `apps/server/ent/schema/group.go` | `name`, `description` |
| `GroupMembership` | `apps/server/ent/schema/group_membership.go` | `user_id`, `group_id`, `role` (member/leader) |
| `DatabaseConnection` | `apps/server/ent/schema/database_connection.go` | `name`, `engine`, `host`, `port`, `database_name`, `password_ciphertext`, `is_enabled` |
| `DatabaseGrant` | `apps/server/ent/schema/database_grant.go` | `group_id`, `connection_id`, `access_level` (view_only/view_edit) |

---

## 12. Testing

### 12.1 Unit Tests

| File | Coverage |
|:---|:---|
| `apps/server/internal/queue/queue_test.go` | Claim/finish, stale heartbeat reclaim, checkpoint guard, transient retry, cancel |
| `apps/server/internal/service/migration_test.go` | Submit requires leader, approve requires current leader, validate write batch |
| `apps/server/internal/handler/migration2_test.go` | Approvals flow denial, reject flow, hide rollback filter, cancel job, batch revert, irreversible rollback |
| `apps/server/internal/worker/worker_test.go` | Simple migration, rollback uses original down, batch checkpoints, batch cancel, transient retry |
| `apps/server/internal/worker/bigdataset_test.go` | Large dataset batch (>1s unbatched UPDATE, then same dataset per batch) |
| `apps/server/internal/observability/observability_test.go` | Scrub credentials, log passthrough, JSON logs, metrics |
| `apps/server/internal/access/access_test.go` | Effective access computation |

### 12.2 Integration Test Harness

**File**: `apps/server/internal/handler/harness_test.go`
- `newTestEnv()` → isolated schema + ent client + target connection
- `login()` → get cookie + CSRF token
- `do()` → HTTP request dengan cookie + CSRF

### 12.3 Test Database

- `TEST_DATABASE_URL` env var → isolated Postgres schema per test.
- `docker-compose.test.yml` → throwaway Postgres 16 container.

---

## 13. Bonus Features

### 13.1 Stress Testing (k6)

**File**: `k6/stress.js`

**Skenario**:
- `reads` (ramping-vus): 2m ramp to 10 VU → 1m hold → 3m ramp to 50 VU → 2m hold → 2m ramp down.
- `jobs` (ramping-arrival-rate): 2m ramp to 1/10s → 3m ramp to 6/10s → 2m ramp down.

**Thresholds**: `p95 < 500ms`, `error rate < 5%`.

**Hasil** (README lines 480-500):
- Ramp 0→10 VU: p50 ~60-120ms, p95 ~200-300ms, 0% error.
- Peak 50 VU + jobs: p50 ~900ms, p95 ~5s, 0% error (p95 > threshold due to session row lock contention).
- Ramp down: recovery < 300ms.

### 13.2 CodeQL SAST

**Files**:
- Workflow: `.github/workflows/codeql.yml`
- Findings: `docs/codeql-findings.md`

**Hasil**: 5 alert `go/sql-injection` (high) di `internal/target`:
- 2 diperbaiki: `PostgresDialect.GuardRead` + keyword allowlist (commit `fac0f15`).
- 3 diterima dengan mitigasi berlapis (read-only transaction, identifier validation, immutable approved SQL).

### 13.3 Seed Script

**File**: `scripts/native/task-5.sh`
- Seed 2M rows ke `orpbal_demo_events` di target database.
- Measure unbatched UPDATE duration (spec: > 1s).
- Seed platform DB: group, leader, grant, 2 approved migrations.

### 13.4 Observability Stack

**Files**: `observability/`
- `otel-collector-config.yaml` → OTLP receiver → Loki + Tempo + redaksi
- `loki-config.yaml` → log backend
- `tempo-config.yaml` → trace backend
- `prometheus.yml` → scrape `app:8080`, `worker:9090`, `otel-collector:8889`
- `grafana/dashboards/orpbal-observability.json` → dashboard
- `grafana/provisioning/` → datasource + derived field `trace_id` → Tempo

---

## 14. Quick Demo Script

### Pre-requisites
```bash
docker compose up --build
# Wait for all health checks
```

### Demo Flow

1. **Login** → `http://localhost:3000/login` → admin credentials.
2. **Create Connection** → Admin → Connections → add target DB (e.g., `localhost:5433`).
3. **Create Group + Leader** → Admin → Groups → create group, add member as leader.
4. **Grant Access** → Admin → Grants → assign group × connection × `view_edit`.
5. **Create Migration** → Databases → select DB → Migrations → Create → fill SQL up/down + batch config.
6. **Submit** → status → `pending_review` → approval rows created per group.
7. **Approve** → Approvals page → approve as leader → job created → `queued`.
8. **Monitor** → Job detail page → polling shows `running` → `success` (or `partial` for batch).
9. **Rollback** → Migrations page → select applied migration → Rollback → submit → approve → worker runs `sql_down`.
10. **Hide Rollback** → Migrations page → checkbox → see filtered history.
11. **Observability** → Grafana `http://localhost:3001` → see metrics, logs, traces.

### Batch Migration Demo
1. Seed data: `scripts/native/task-5.sh` → 2M rows + timing probe.
2. Create migration with batch config (cursor_column=`id`, batch_size=10000, template with `{{last_id}}`/`{{upper_id}}`).
3. Submit → approve → monitor job detail → see `batches_done`/`rows_done` increment.
4. Compare: unbatched UPDATE (>1s) vs batch migration (per-batch progress visible).

### Observability Demo
1. Open Grafana → Dashboard → "Orpbal — Migration Observability".
2. Run a migration → see `orpbal_jobs`, `orpbal_migration_duration_seconds`, etc.
3. Click trace_id in Loki logs → opens trace in Tempo.
4. See `trace_id`/`span_id` on every log line.

---

## 15. Key Design Decisions & Trade-offs

| Decision | Rationale | Location |
|:---|:---|:---|
| **Checkpoint AFTER batch commit** | Cross-DB 2PC ditolak; crash window = satu batch idempoten diulang | `worker.go` → `runBatch()` (line ~320-330) |
| **Rollback pakai SQL asli** | Immutable per spec; SQL yang pernah dieksekusi tidak boleh diubah | `worker.go` → `execute()` (line ~190-195) |
| **Advisory lock per connection** | Satu connection hanya satu worker; parallelism = lebih banyak worker | `queue.go` → `Claim()` (line ~120-135) |
| **Sequential worker** | Satu job per process; simpler than in-process concurrency | `worker.go` → `Runner` struct |
| **Hide rollback = view filter** | Data tidak pernah dihapus; filter berdasarkan `reverted_execution_id` | `migration2_handler.go` → `hiddenByRollback()` (line 50-66) |
| **Leader gating** | Spec: semua leader group yang punya grant harus approve | `service/migration.go` → `CreateExecutionWithApprovals()` (line 216-262) |
| **Traceparent on job row** | API → worker trace propagation tanpa message broker | `migration.go` → `Approve()` (line ~550), `queue.go` → `Claim()` (line ~100) |
| **Retry transient only** | Error class `40XXX`/`08XXX`/`57XXX` = environmental, worth retrying | `queue.go` → `isTransient()` (line 200-206) |
| **Max 3 attempts** | Prevent infinite retry loops | `queue.go` → `maxAttempts = 3` (line 21) |
| **Heartbeat 5s, grace 30s** | Worker crash detection without false positives | `worker.go` → `HeartbeatInterval = 5s` (line 28), `claimGrace = 30s` (line 32) |

---

## 16. File Index (Quick Reference)

### Backend Core
```
apps/server/cmd/server/main.go          — API entrypoint
apps/server/cmd/worker/main.go          — Worker entrypoint
apps/server/internal/auth/service.go    — Session service
apps/server/internal/auth/middleware.go — Auth + CSRF middleware
apps/server/internal/access/access.go   — RBAC (effective access)
apps/server/internal/service/migration.go — Workflow state machine
apps/server/internal/queue/queue.go     — Job queue protocol
apps/server/internal/worker/worker.go   — Worker executor
apps/server/internal/handler/migration2_handler.go — M2 handlers
apps/server/internal/target/target.go   — Target DB manager
apps/server/internal/target/postgres.go — PostgreSQL dialect
apps/server/internal/observability/     — Logging, metrics, setup
apps/server/internal/tracing/tracing.go — OTel tracing
apps/server/internal/database/database.go — Platform DB init
apps/server/internal/bootstrap/admin.go — Bootstrap admin
apps/server/internal/security/          — Password, crypto, csrf, session, token
```

### Ent Schema
```
apps/server/ent/schema/migration.go
apps/server/ent/schema/migration_execution.go
apps/server/ent/schema/migration_job.go
apps/server/ent/schema/migration_approval.go
apps/server/ent/schema/schema_snapshot.go
apps/server/ent/schema/platform_user.go
apps/server/ent/schema/session.go
apps/server/ent/schema/group.go
apps/server/ent/schema/group_membership.go
apps/server/ent/schema/database_connection.go
apps/server/ent/schema/database_grant.go
```

### Frontend
```
apps/web/src/App.tsx                    — Routes
apps/web/src/auth/session.tsx           — Session provider
apps/web/src/auth/guards.tsx            — Route guards
apps/web/src/layouts/AppLayout.tsx      — Layout + nav
apps/web/src/lib/api.ts                 — API client
apps/web/src/lib/migrations.ts          — Migration API + Zod schemas
apps/web/src/lib/useApi.ts              — useLoad/useMutation/useAction
apps/web/src/pages/MigrationsPage.tsx   — Migration authoring + history
apps/web/src/pages/JobDetailPage.tsx    — Job polling
apps/web/src/pages/ApprovalsPage.tsx    — Approval inbox
apps/web/src/pages/databases/[id].tsx   — Database detail
apps/web/src/pages/admin/*.tsx          — Admin pages
```

### Config & Infra
```
docker-compose.yml                      — Service orchestration
observability/otel-collector-config.yaml — OTel Collector
observability/loki-config.yaml           — Loki
observability/tempo-config.yaml          — Tempo
observability/prometheus.yml             — Prometheus scrape
observability/grafana/dashboards/orpbal-observability.json — Dashboard
observability/grafana/provisioning/      — Grafana provisioning
```

### Tests
```
apps/server/internal/queue/queue_test.go
apps/server/internal/service/migration_test.go
apps/server/internal/handler/migration2_test.go
apps/server/internal/handler/harness_test.go
apps/server/internal/worker/worker_test.go
apps/server/internal/worker/bigdataset_test.go
apps/server/internal/observability/observability_test.go
apps/server/internal/access/access_test.go
```

### Bonus
```
k6/stress.js                            — k6 stress test
.github/workflows/codeql.yml            — CodeQL SAST
docs/codeql-findings.md                 — Findings + decisions
scripts/native/task-5.sh                — Seed script
```

---

## 17. Environment Variables

### Backend (`apps/server/.env`)
| Variable | Required | Default | Description |
|:---|:---|:---|:---|
| `DATABASE_URL` | Yes | - | Platform PostgreSQL connection string |
| `ORPBAL_ENCRYPTION_KEY` | Yes | - | 32-byte base64 key for target credential encryption |
| `ORPBAL_BOOTSTRAP_ADMIN_USERNAME` | No | `admin` | Bootstrap admin username |
| `ORPBAL_BOOTSTRAP_ADMIN_PASSWORD` | No | `Admin!23` | Bootstrap admin password |
| `APP_ENV` | No | `development` | `production` enables Secure cookies |
| `APP_ORIGIN` | No | `http://localhost:4321` | Allowed frontend origin |
| `HOST` | No | `0.0.0.0` | Bind host |
| `PORT` | No | `8080` | Bind port |
| `LOG_LEVEL` | No | `debug` | `production` = JSON logs |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | No | - | OTel Collector endpoint |
| `OTEL_SERVICE_NAME` | No | `orpbal-server` | Service name for spans/logs |

### Worker (`apps/server/cmd/worker`)
| Variable | Required | Default | Description |
|:---|:---|:---|:---|
| `DATABASE_URL` | Yes | - | Platform PostgreSQL |
| `ORPBAL_ENCRYPTION_KEY` | Yes | - | Same as server |
| `WORKER_ID` | No | hostname | Worker identity |
| `ORPBAL_POLL_INTERVAL` | No | `1s` | Poll interval when no job |
| `ORPBAL_METRICS_ADDR` | No | `:9090` | Metrics endpoint |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | No | - | OTel Collector endpoint |
| `OTEL_SERVICE_NAME` | No | `orpbal-worker` | Service name |

### Frontend (`apps/web/.env`)
| Variable | Required | Default | Description |
|:---|:---|:---|:---|
| `SERVER_URL` | No | `http://localhost:8080` | Backend URL (dev proxy only) |
| `HOST` | No | `0.0.0.0` | Vite bind host |
| `PORT` | No | `4321` (dev) / `3000` (prod) | Vite port |

---

## 18. Verification Commands

### Backend
```bash
cd apps/server
go vet ./...
go test ./...
```

### Frontend
```bash
bun run check-types
bun run test
bun run build
```

### Integration
```bash
bun run test:integration
```

### Metrics Smoke Test
```bash
curl -s http://localhost:8080/metrics | grep orpbal_
curl -s http://localhost:9090/metrics | grep orpbal_
```

### Code Generation
```bash
cd apps/server
go generate ./ent
go generate ./internal/api
```
