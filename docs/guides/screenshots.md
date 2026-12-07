# PodCairn in pictures

[Project overview](../../README.md) · [Operator guide](../operator-guide.md)

These are unmodified, 1440 × 900 browser captures of the development application at
[2a7d3a6](https://github.com/Certain1989/PodCairn/tree/2a7d3a61d32efa4cc25c94522a32d719b73051b8).
The application interface is unchanged in the subsequently integrated
[revision a2173f2](https://github.com/Certain1989/PodCairn/tree/a2173f2469611de75619e72b17efd9b5091f3e96);
the intervening application-tree difference is a regression test. All data and
artwork are synthetic fixtures. Screens deliberately show incomplete and
unhealthy states as well as ordinary controls; they are not production
archive evidence or the published v1.0.0 interface.

## Catalogue and archive history

**Subscriptions.** See recorded acquisition, verification and associated-material status at a glance.

![Dark subscription catalogue](../screenshots/catalogue.png)

| Explorer | Episode inspection |
| --- | --- |
| [![Search and filter known episodes](../screenshots/explorer.png)](../screenshots/explorer.png) | [![Inspect associated material and recorded evidence](../screenshots/episode-inspection.png)](../screenshots/episode-inspection.png) |

**Large histories.** Move between bounded pages without an artificial lifetime episode limit.

![Light episode table showing 100 of 205 synthetic episode entries](../screenshots/episode-pagination.png)

## Acquisition and publisher changes

| Preview filters | Reconcile publisher identities |
| --- | --- |
| [![Light filter preview showing recorded effects](../screenshots/filter-preview.png)](../screenshots/filter-preview.png) | [![Light reconciliation preview showing proposed mappings](../screenshots/reconciliation.png)](../screenshots/reconciliation.png) |

Preview date and regex exclusions before applying them. Review a proposed
publisher identity mapping before explicitly confirming; original local
identity, paths and retained bytes remain independent of current publisher
agreement. See [feed ingestion](ingestion.md#publisher-feed-changes-and-source-rotation).

## Observe and monitor

| Problems | Activity |
| --- | --- |
| [![Dark problem overview](../screenshots/current-problems.png)](../screenshots/current-problems.png) | [![Dark scheduler and management job observations](../screenshots/activity.png)](../screenshots/activity.png) |

| Notification settings | Test notification and incident observations |
| --- | --- |
| [![Dark administrator notifications with Gotify selected](../screenshots/notifications.png)](../screenshots/notifications.png) | [![Light saved-destination test and delivery status](../screenshots/notification-test.png)](../screenshots/notification-test.png) |

Delivery is optional. Configure a webhook, Gotify or ntfy receiver, test the
saved destination, and review recorded problems in PodCairn.
See [administrator notifications](../operator-guide.md#administrator-notifications).

## Storage and recovery

| Storage | Catalogue backups |
| --- | --- |
| [![Light logical archive totals and filesystem capacity](../screenshots/archive-storage.png)](../screenshots/archive-storage.png) | [![Light catalogue snapshot schedule and manual confirmation](../screenshots/catalogue-backups.png)](../screenshots/catalogue-backups.png) |

Recorded ownership and live filesystem capacity are separate observations.
Catalogue snapshots do not include media; keep complete verified backups of
both roots. See [backup and restore](backup-and-restore.md).

## Access and network trust

| Private RSS | Trusted private HTTPS |
| --- | --- |
| [![Dark archive RSS distribution status and Basic Auth feed address](../screenshots/private-rss.png)](../screenshots/private-rss.png) | [![Light restored network rules requiring review](../screenshots/network-settings.png)](../screenshots/network-settings.png) |

Private RSS is explicitly enabled, per archive. Trusted private HTTPS
destinations require explicit authorization; restored network authority
requires review. See [private RSS](private-rss.md) and
[authentication and network policy](authentication.md).
