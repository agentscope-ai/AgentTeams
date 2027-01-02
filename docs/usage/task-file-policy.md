# Task file size policy

Administrators can change the per-file limit under Settings → Task files. Saving applies to subsequent transfers without restarting services. The persisted override takes precedence over the deployment setting. Reset restores that setting. The authenticated GET /api/v1/files/policy response includes a revision for admins. PUT to the same endpoint with that revision and either maxBytes or reset=true. Reload on HTTP 409.

Set `AGENTTEAMS_FILE_MAX_SIZE=1GiB` on the Controller service and recreate
the service with the updated environment. The embedded Controller accepts
the same variable. Leave it unset for the 256 MiB default. Values
are positive integers in bytes, MiB or GiB, up to 5 GiB for a single
conditional object-store PUT. Invalid settings return an error on policy
queries and new uploads. Check the effective limit with an authenticated
`GET /api/v1/files/policy`. For 1 GiB the Worker response is `{"maxBytes":1073741824}`.

Upgrade the Controller first, then use Harness images built with the matching
TeamHarness bundle and agt CLI. Older tools may still reject files above
64 MiB. New tools fall back to 64 MiB on a legacy Controller returning 404
for the policy endpoint. Changes to the Controller environment require a
restart. Workers read the limit when preparing an upload.

The limit applies per task file, including intermediate outputs and each
file in a submission. Existing published artifacts remain downloadable
by authorized users after lowering the limit. For large outputs, chat
delivers a versioned task reference. Download the original from the task
if an older chat client only displays the notice. Preview budgets and
limits on ordinary Matrix uploads, personal files and packages are unchanged.

Allow temporary disk space on both the Worker and Controller. The CLI
snapshots all files in a submission before publishing any of them, so
budget for their combined size. The Controller uses temporary storage per
concurrent transfer for integrity checks and retry safety. Avoid sending
dummy files to probe capacity. Compare the local size to the policy and
check proxy, storage and timeout limits on the actual network path.
