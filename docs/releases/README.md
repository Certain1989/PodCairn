# Release notes

The [releases page](https://github.com/Certain1989/PodCairn/releases) shows which versions are
published. The newest version below may still be in preparation.

| Version | Notes |
| --- | --- |
| [v1.0.0](https://github.com/Certain1989/PodCairn/releases/tag/v1.0.0) | [Historical release notes at the tag](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/releases/v1.0.0.md); use the [tagged operator guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md) and the image digest recorded in the release. |
| [v2.0.0-beta.1](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.1) | [Beta notes](v2.0.0-beta.1.md). A beta for testing with no upgrade guarantee to later betas or 2.0.0; see the [version policy](../maintenance.md#release-preparation). |
| [v2.0.0-beta.2](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.2) | [Beta notes](v2.0.0-beta.2.md). Schema 34; archives created with beta 1 are refused. |
| [v2.0.0-beta.3](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.3) | [Beta notes](v2.0.0-beta.3.md). Schema 36; archives created with beta 2 or earlier are refused. |
| [v2.0.0-beta.4](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.4) | [Beta notes](v2.0.0-beta.4.md). Schema 37; archives of beta 3 are upgraded at the first start. |
| [v2.0.0-beta.5](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.5) | [Beta notes](v2.0.0-beta.5.md). Schema 38; archives of beta 3 and beta 4 are upgraded at the first start. |
| [v2.0.0-beta.6](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.6) | [Beta notes](v2.0.0-beta.6.md). Schema 39; archives of beta 3 to beta 5 are upgraded at the first start. |
| [v2.0.0-beta.7](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.7) | [Beta notes](v2.0.0-beta.7.md). Schema 39 as in beta 6; archives of beta 5 are upgraded at the first start. |
| [v2.0.0-beta.8](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.8) | [Beta notes](v2.0.0-beta.8.md). Schema 40; archives of beta 6 and beta 7 are upgraded at the first start. |
| [v2.0.0-beta.9](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.9) | [Beta notes](v2.0.0-beta.9.md). Schema 40 as in beta 8; archives of beta 6 and beta 7 are upgraded at the first start. |
| [v2.0.0-beta.10](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.10) | [Beta notes](v2.0.0-beta.10.md). Schema 40 as in beta 8 and beta 9; archives of beta 6 and beta 7 are upgraded at the first start. |
| [v2.0.0-beta.11](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0-beta.11) | [Beta notes](v2.0.0-beta.11.md). Schema 40 as in beta 8 to beta 10; archives of beta 6 and beta 7 are upgraded at the first start. |
| [v2.0.0](https://github.com/Certain1989/PodCairn/releases/tag/v2.0.0) | [Release notes](v2.0.0.md). Stable. Schema 40 as in beta 8 to beta 11; archives of beta 6 and beta 7 are upgraded at the first start. Changes since then: [unreleased](unreleased.md). |

For each publication, maintain versioned notes covering actual changes,
supported platforms, compatibility, limitations and verified image identity.
The release workflow records the exact OCI index digest and corresponding
source evidence. A successful CI run, a version file or prepared notes do not
establish release publication or deployment. The published v1.0.0 archive
format and that of 2.0.0 are incompatible; do not use the setup
instructions of 2.0.0 to convert such an archive.
