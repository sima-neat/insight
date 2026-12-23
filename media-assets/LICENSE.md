# Media Asset License

Each media asset generated and published from this folder keeps the license of
its source video. `sources.json` names it for every source, with `license` (an
SPDX identifier), `attribution`, and `source_url`, and the published
`index.json` repeats them in its `sources` list.

## SiMa.ai footage

Sources with `"attribution": "SiMa.ai"` and `"license": "CC-BY-NC-4.0"` are
licensed under the Creative Commons Attribution-NonCommercial 4.0 International
License (CC BY-NC 4.0):

https://creativecommons.org/licenses/by-nc/4.0/

These assets are provided for non-commercial testing, evaluation, and
demonstration purposes only. You may copy, redistribute, and use the assets for
those non-commercial purposes, provided attribution is preserved where practical.

Commercial use, resale, paid redistribution, or use of these assets as part of a
commercial product or paid service is not permitted without prior written
permission from SiMa.ai.

## Third-party footage

Any other source is used under the license its `license` field names, from the
author its `attribution` field names, as published at its `source_url`. Keep
the attribution when you redistribute it.

This license notice applies only to the media assets generated or published by
the Insight media-assets pipeline. It does not change the license terms for the
Insight source code or any third-party software used by the pipeline.
