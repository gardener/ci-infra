# protect-restricted-prow-labels

`protect-restricted-prow-labels` is a Prow external plugin that enforces that certain labels are
only ever set by Prow's own automation (the GitHub App this plugin runs as, referred to as the
_Prow user_).

## Why

The upstream [`approve`](https://github.com/kubernetes-sigs/prow/tree/main/pkg/plugins/approve)
and [`lgtm`](https://github.com/kubernetes-sigs/prow/tree/main/pkg/plugins/lgtm) plugins own the
`approved` and `lgtm` labels. However, a user with write access can still add these labels
manually via the GitHub UI and thereby bypass the review process:

- The `approve` plugin reacts to a manually added `approved` label only by posting a
  notification that _"Approval requirements bypassed by manually added approval."_. It does not
  remove the label.
- The `lgtm` plugin does nothing at all when the `lgtm` label is added manually.

This plugin closes that gap.

## What it does

On every `pull_request` `labeled` event it checks the added label:

- If the label was added by the Prow user, nothing happens.
- Otherwise, if the label is **protected** and the user is **not allowed** to set it, the plugin
  - removes the label again,
  - deletes the `approve` plugin's manual-approval notification (only for the `approved` label),
  - and posts a comment telling the user that manually setting the label is not allowed
    in this GitHub organization.

To keep the noise down, a previous warning for the same label is deleted before a new one is
posted, so there is at most one warning per label on a pull request.

## Restricted labels and commits by disallowed users

Some `label.restricted_labels` labels enable an automated process flow, e.g. `skip-review` lets
Tide merge a pull request without review. A user with write access could abuse this: they let an
allowed user (e.g. renovate) set the label, then push their own commit to the open pull request,
so their change merges without review.

To prevent this, a restricted label is only allowed to stand while **every commit in the pull
request was contributed by a user allowed to set that label**. For each commit the plugin checks
both the GitHub author and the committer:

- the **author** must be an allowed contributor — the Prow user, or an `allowed_users` /
  `allowed_teams` entry;
- the **committer** must be an allowed contributor as well, or GitHub's `web-flow` account — the
  generic committer for commits made through the web UI or API (as renovate's commits use). A
  `web-flow` commit is only accepted when it carries a **verified GitHub signature**, so a commit
  whose committer was merely set to `web-flow` locally (which GitHub does not sign) is rejected.

A commit GitHub cannot attribute to an account (a missing author or committer login) counts as
contributed by a disallowed user. The plugin enforces this on two events:

- `pull_request` `labeled`: when a restricted label is added, if the pull request already contains
  a commit by a disallowed user, the label is removed again.
- `pull_request` `synchronize` (a push to the pull request's head): if a push leaves the pull
  request with a commit by a disallowed user, every restricted label it carries is removed.

Pushing to such a pull request is not forbidden; it simply stops the automated process the label
enables, and the pull request goes through the regular review process. The always protected
`approved` and `lgtm` labels are intentionally left to the upstream `approve` and `lgtm` plugins,
which already drop them on new commits.

Some bots legitimately add commits to a pull request without being entitled to set the label
themselves — e.g. an automation that reformats or tidies the commits of another bot's pull request.
Their logins can be passed via the `--allowed-contributor` flag (repeatable). Such a login is then
treated as an allowed contributor by this commit rule only; it does **not** allow the login to set
a restricted label manually (that still requires an `allowed_users` / `allowed_teams` entry).

## Periodic reconciliation

GitHub webhook deliveries are acknowledged before they are processed and are never redelivered.
If enforcing a label fails after the acknowledgement — e.g. because of a transient GitHub error
or a restart while the event was being handled — that label would otherwise stay forever.

To close this gap, the plugin periodically re-scans the open pull requests in the repos where it
is enabled (`--update-period`, default `1m`, `0` disables it). For every protected label still
present it enforces both rules of the webhook path: it determines, via the issue events, who last
added the label and applies the "only allowed users may set the label" rule, and for a restricted
label that still stands it additionally applies the commit-based rule, removing the label if the
pull request contains a commit by a disallowed contributor (catching a missed `synchronize`). The
enforcement is idempotent, so the reconciliation and the webhook handler can run against the same
pull request without conflicting. The period is kept short on purpose: Tide can merge a pull
request within a couple of minutes once it is approved, so a slower safety net could let a manually
labeled pull request merge before the label is removed.

To keep the GitHub API usage low, the reconciliation uses one search per scope (all protected
labels OR-ed in a single `label:` query) and only fetches the issue events of pull requests whose
`updated_at` changed since the last successful pass (minus a few minutes, as the GitHub search
index can lag behind). A pull request's commits are only fetched when it still carries a restricted
label after the actor rule, i.e. when the commit-based rule actually has to run. On the first pass
after a start it processes all pull requests the search returns. It also does a full pass whenever
the plugin-relevant configuration changes, since a new label, repo or allowed user can bring pull
requests into scope that an earlier pass skipped.

In an HA setup (multiple replicas), the reconciliation runs on a single replica at a time, chosen
via leader election (a `Lease` in the pod's namespace), so the replicas do not reconcile in
parallel. The webhook handler keeps running on all replicas.

## Protected labels

- `approved` and `lgtm` are **always** protected and may be set by the Prow user only.
- Any label configured under the `label` plugin's
  [`restricted_labels`](https://github.com/kubernetes-sigs/prow/blob/main/pkg/plugins/config.go)
  is protected as well. For those labels, the `allowed_users` and `allowed_teams` configured
  there may set the label in addition to the Prow user.

The plugin reads this configuration from the standard Prow `plugins.yaml`, so no separate
configuration file is required. Example:

```yaml
label:
  restricted_labels:
    gardener:
    - label: skip-review
      allowed_users:
      - renovate[bot]

external_plugins:
  gardener:
  - name: protect-restricted-prow-labels
    events:
    - pull_request
```

## Notes

- Deleting the `approve` plugin's manual-approval notification is best-effort: the approve
  plugin reacts to the same label event, so the notification might not exist yet when this
  plugin runs. If the notification appears afterwards, the approve plugin removes it itself once
  the `approved` label is gone.
