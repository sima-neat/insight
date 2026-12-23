# Insight Media Assets

This folder contains the asset conversion pipeline used to publish reusable Insight
media files.

Each generated media asset keeps the license of its source video, as
`sources.json` names it. SiMa.ai footage is licensed under
[CC BY-NC 4.0](https://creativecommons.org/licenses/by-nc/4.0/) for
non-commercial testing, evaluation, and demonstration purposes only. See
[`LICENSE.md`](LICENSE.md).

## Add a source

Every source in `sources.json` names where it came from and its license, and
`build_media_assets.py` refuses to run when one does not:

| Field | Value |
| --- | --- |
| `id` | Catalog id, such as `sj_highway`; also the folder name of its renditions |
| `title`, `description` | What the scene shows |
| `file` or `url` | The raw video: a file under `base_url`, or a full URL |
| `source_url` | Where the video was published, such as its YouTube page |
| `license` | SPDX identifier of its license, such as `CC-BY-4.0` or `CC0-1.0` |
| `attribution` | The author or owner to credit |

Choose third-party videos whose license has no NonCommercial (NC) or
NoDerivatives (ND) restriction, such as CC BY or CC0: the catalog is public,
and examples built on it are shown to customers.

Add the source in a pull request, then run the "Media Asset Conversion and
Publishing" workflow with its `source_id` after the pull request merges. A
change to `source_url`, `license`, or `attribution` alone updates the source
record without rebuilding or re-reading its renditions.

Run locally:

```bash
python3 media-assets/build_media_assets.py \
  --sources media-assets/sources.json \
  --output dist/media-assets
```

The script downloads each source video, generates the configured resolution, frame
rate, and codec renditions with `ffmpeg`, probes the outputs with `ffprobe`, and
writes `index.json` for tools and workflows to consume.

Use `--regenerate` to rebuild outputs even when an existing destination manifest
already lists them.

The GitHub publishing workflow shards conversion by source video and profile
group, uploads each completed rendition directly to the durable `media-assets/`
artifact prefix, and updates a per-run shard index as progress is made. If a
long conversion job is cancelled or times out, already uploaded files can be
reused by a later run instead of being transcoded again. The canonical
`media-assets/index.json` is refreshed only after all workflow shards complete
successfully, avoiding concurrent writes from parallel jobs.
