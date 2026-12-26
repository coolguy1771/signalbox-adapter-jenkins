# signalbox-adapter-jenkins

Starts, finds and stops Jenkins builds. Configuration is in the README of
`signalbox-sdk`. The credential file holds `user:api-token`.

## Prepare a job

The job must declare this parameter. The adapter refuses to start a job without it,
because Jenkins drops an undeclared parameter silently and the build could not be
found again after a lost response.

```groovy
parameters {
  string(name: 'SIGNALBOX_CORRELATION_ID')
  string(name: 'SIGNALBOX_REF')      // optional
  string(name: 'SIGNALBOX_REVISION') // optional
}
```

Permissions: Overall/Read, Job/Read, Job/Build, and Job/Cancel to stop builds.

## Limits

- A lookup reads the queue and the last 100 builds. If the build is in neither and
  the job has 100 or more, the operation goes to `NEEDS_OPERATOR`.
- Someone who removes the build from the queue by hand makes it look as if it never
  started, and core will start it again.
- `Conclusion` in `internal/jenkins/conclusion.go` is still to be written.
- Discovery and logs are not implemented.

## Release

Push a tag such as `v0.1.0`. The tag must match
`version` in the manifest. GoReleaser publishes archives and images with checksums, a signature, SBOMs
and provenance. A release fails while `go.mod` still replaces a module with a local
directory. `make snapshot` builds everything locally without publishing.
