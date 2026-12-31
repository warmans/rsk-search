# Working on Scrimpton transcripts

Use this workflow for audio alignment and dialogue recovery. Keep the reviewed transcript as the source of wording, speaker attribution and community annotations. Use the current recording as the source of playback times.

## Native audio perception

**Native audio perception is required for listening decisions.** As of 30 December 2026, the project owner identifies Astra 6.3 as the only model available in this workflow with that capability. Check the active session can actually hear audio clips before claiming a listening review.

Speech recognition can locate a candidate passage. It often misses overlapping voices, laughter, interruptions and short replies. Listen to the original speech with context on both sides before adding missing dialogue, changing a speaker, resolving ambiguous words or accepting a questionable alignment. Replay at normal speed and compare competing positions. Record the episode, range, evidence and any uncertainty.

Without direct audio access, continue mechanical checks and prepare candidate matches. Leave listening decisions for a capable session or human reviewer. Never describe reading an automatic transcript as listening.

## Align an episode

1. Start from current upstream main. Check the episode JSON in `server/var/data/episodes`. Record the Git revision, source filename, checksum and decoded duration. Confirm the player serves the same edition. XFM moved to v1.4.4 in [#108](https://github.com/warmans/rsk-search/issues/108). Recheck the edition each time.
2. Generate time-coded speech locally. Match distinctive phrases in sequence and check neighboring matches. Compare the beginning, middle and end, plus both sides of every cut. Edits change the offset within an episode. A runtime difference alone cannot tell you where to move a line.
3. Preserve good starts. Set `timestamp_inferred` to `false` for reliable starts supported by audio. Keep estimates inferred. Recheck existing fixed starts when the recording changes. JSON timestamps and durations are nanoseconds, while `audio_duration_ms` is milliseconds.
4. Investigate unmatched speech in both directions. Distinguish dialogue from music, adverts and silence. Never invent words or delete a passage because recognition skipped it. Keep substantial recoveries separate from timing-only changes.
5. Preserve line IDs, text, actors, songs, trivia, ratings, tags, credits and unrelated metadata during retiming. Keep recordings, model files and temporary output out of Git.

## Validate before opening a PR

From `server/`, build the current binary and test a disposable copy of the episode. Substitute the appropriate episode ID.

```sh
make build
go test ./pkg/transcript
ep=xfm-S3E10
scratch=$(mktemp -d)
mkdir "$scratch/episodes"
file="ep-$ep.json"
cp "var/data/episodes/$file" "$scratch/episodes/"
./bin/rsk-search data infer-missing-offsets --input-path "$scratch/episodes"
cp "$scratch/episodes/$file" "$scratch/first.json"
./bin/rsk-search data infer-missing-offsets --input-path "$scratch/episodes"
diff -u "$scratch/first.json" "$scratch/episodes/$file"
diff -u "var/data/episodes/$file" "$scratch/first.json"
```

Review first-pass changes, including durations on fixed lines. Repeat until both diffs are empty. Go distributes time by text length between fixed starts. Stability only proves repeatability. Check ordered starts, nonnegative durations, episode bounds, gap lengths and song transitions separately.

Spot-check playback in the local Scrimpton player, including the largest corrections. Run `git diff --check` and review the complete diff. Report how many episodes and lines changed, how many starts were measured or estimated, which clips were heard and what still needs review.

It is advisable to run a full `make dev.refresh-transcripts` before pushing to ensure all relevant scripts have been applied to the transcripts.  