## What

<!-- one paragraph: what this PR delivers -->

## Checklist

- [ ] `make check` passes locally (gofmt, vet, functional + `test-race`, depcheck)
- [ ] **Clean-room affirmation**: I did not open any Tier B (LGPL/GPL)
      source (LAME, Shine or its ports, ffmpeg, faad) while implementing
      code in this PR
- [ ] Any Tier A ports are attributed in `THIRD-PARTY-NOTICES.md` and the
      MAINTENANCE.md reference ledger
- [ ] Sample-affecting changes bump the node's `Version()`
- [ ] New parsers ship with fuzz targets and obey the hostile-input
      invariants
- [ ] Unfinished codecs remain unregistered in `format`/`/caps`
