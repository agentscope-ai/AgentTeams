---
name: happyshrimp-music
description: Create original music, score a video or revise a selected section of an authorized recording with HappyShrimp 2.0.
assign_when: You need to generate music or revise a song with HappyShrimp 2.0.
---

# HappyShrimp music

Use Python 3 and your assigned Beijing Model Studio credential. You need
`HAPPYSHRIMP_API_KEY` (or `DASHSCOPE_API_KEY`) and `HAPPYSHRIMP_BASE_URL`
set to `https://<workspace-id>.cn-beijing.maas.aliyuncs.com/api/v1`.
Keep credentials in the Worker environment. Never paste keys, signed URLs
or Base64 data into chat. Check the requested number of versions and any
approval gate before submitting a billed job.

Use the Task's prepared scratchDirectory as SCRATCH and outputDirectory as OUT.
Set SKILL to your installed happyshrimp-music directory. Give each requested
version a distinct state file in scratch, and keep that file for recovery.

```sh
python3 "$SKILL/scripts/music.py" --state "$SCRATCH/v1.json" --output "$OUT" \
  --prompt "清晨城市短片配乐，钢琴引子，第十秒加入轻柔的鼓点" --seconds 60 --instrumental
```

You can use 10–600 seconds, a title up to 50 characters and up to 5000
characters each for the final prompt and lyrics. For vocals omit
`--instrumental` and optionally pass `--lyrics "$SCRATCH/lyrics.txt"`
with the approved UTF-8 lyrics. Use up to three ordered `--ref` arguments
and describe how you want to use each one. Only use authorized references.
Use MP3 or WAV, 320 KB–25 MB each, 16–48 kHz, 10–600 seconds. Prefer the
matching MP3 for long WAV masters. You can also use authorized public HTTPS URLs.

For a message marked 【改歌 …】 match the exact file, task and version.
Convert each mm:ss.sss timestamp to seconds. Use the full original as
audio 1 so you preserve context. Use the requested change as your prompt.
If you cannot identify the source, ask for the source before submitting.

```sh
python3 "$SKILL/scripts/music.py" --state "$SCRATCH/v2.json" --output "$OUT" \
  --ref "$ORIGINAL_MP3" --edit 10.5 25 --prompt "鼓点换成轻快的木吉他，保留钢琴旋律"
```

Resume the same job after a timeout (exit 2), interrupted download or transient
query error. Use `--wait 0` to check once. Never repeat a POST to poll.

```sh
python3 "$SKILL/scripts/music.py" --resume --state "$SCRATCH/v2.json" --output "$OUT"
```

If no task ID was recorded, check submission history before making another
paid request. For 401 verify the workspace and credential binding. For
403 AccessDenied.Unpurchased report the model activation blocker. Do not
substitute a different model or claim a completed song on failure.

Verify both downloaded files and the actual duration. Use the native Task
submit action with both relative filenames from the final JSON. Report the
requested edit range and any timing differences. Keep the earlier take for
comparison. Treat edit boundaries and target duration as model instructions,
not a guarantee of sample-accurate preservation.

[API reference](https://help.aliyun.com/zh/model-studio/happyshrimp-music-generation-api-reference)
