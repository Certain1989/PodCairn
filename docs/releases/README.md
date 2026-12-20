# Release notes

| Status | Version / source | Notes |
| --- | --- | --- |
| Published | [v1.0.0](https://github.com/Certain1989/PodCairn/releases/tag/v1.0.0) | [Historical release notes at the tag](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/releases/v1.0.0.md); use the [tagged operator guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md) and the image digest recorded in the release. |
| Prepared pre-release | 2.0.0-beta.1 | [Beta notes](v2.0.0-beta.1.md). A beta for testing with no upgrade guarantee to later betas or 2.0.0; see the [version policy](../maintenance.md#release-preparation). Not published until the release workflow and owner publish it. |

For each publication, maintain versioned notes covering actual changes,
supported platforms, compatibility, limitations and verified image identity.
The release workflow records the exact OCI index digest and corresponding
source evidence. A successful CI run, a version file or prepared notes do not
establish release publication or deployment. The published v1.0.0 archive
format and the current development baseline are incompatible; do not use
development setup instructions to convert an existing archive.
