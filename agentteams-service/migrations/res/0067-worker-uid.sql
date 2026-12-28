-- R4b grants G1 (B+): persistent worker_uid, service-issued at first import
-- (mirrors human_uid / team_uid). Anchored on res.workers so the controller
-- can resolve worker name -> worker_uid for X-Atf-Principal-UID. Nullable
-- until backfilled on the next import; unique so grants never collide.
ALTER TABLE workers
  ADD COLUMN worker_uid CHAR(26) NULL,
  ADD UNIQUE KEY uk_workers_worker_uid (worker_uid);
