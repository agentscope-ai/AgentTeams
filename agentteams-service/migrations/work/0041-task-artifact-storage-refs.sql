-- 0041-task-artifact-storage-refs.sql
-- 04 (MinIO -> RustFS) artifact-ref contract: task_artifacts must keep the
-- storage identity so a MinIO->RustFS switch/migration and MinIO EOL can map
-- refs without touching bytes:
--   provider / bucket / object_key / version_id / etag / sha256 / size /
--   snapshot_id
-- object_key/sha256/size already exist; add the provider/bucket/version/etag/
-- snapshot identity used by the controller Storage API.
ALTER TABLE task_artifacts
  ADD COLUMN provider   VARCHAR(32)  NULL AFTER object_key,
  ADD COLUMN bucket     VARCHAR(191) NULL AFTER provider,
  ADD COLUMN version_id VARCHAR(191) NULL AFTER bucket,
  ADD COLUMN etag       VARCHAR(128) NULL AFTER sha256,
  ADD COLUMN snapshot_id VARCHAR(64)  NULL AFTER etag,
  ADD KEY idx_task_artifacts_storage (provider, bucket, snapshot_id);
