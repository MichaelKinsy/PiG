### Fixed

- Resuming a file-backed session and estimating its context usage no longer load plain custom entry bodies into the replay caches. Explicit history reads still return the complete records. <!-- fix: b5895e916e --> <!-- cause: The context branch and projection caches independently decoded opaque custom records that contribute no model messages. --> <!-- tests: TestResumeAndContextUsageSkipOpaqueCustomBodies -->
