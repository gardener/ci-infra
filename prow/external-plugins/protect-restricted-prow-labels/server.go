// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/labels"
	"sigs.k8s.io/prow/pkg/pluginhelp"
	"sigs.k8s.io/prow/pkg/plugins"
	"sigs.k8s.io/prow/pkg/plugins/approve/approvers"
)

const pluginName = "protect-restricted-prow-labels"

// warningMarkerPrefix starts the invisible HTML comment appended to every warning this plugin
// posts, so it can find and replace its own previous warnings. The marker includes the label and
// the reason (see warningMarker), keeping at most one warning per label and reason on a pull
// request.
const warningMarkerPrefix = "<!-- protect-restricted-prow-labels"

// Warning reasons distinguish the markers of the two kinds of warning the plugin posts for the
// same label, so they are deduplicated independently instead of overwriting each other.
const (
	warningReasonManualLabel       = "manual-label"
	warningReasonCommitContributor = "commit-contributor"
)

// warningMarker returns the marker identifying a warning about the given label and reason.
func warningMarker(label, reason string) string {
	return fmt.Sprintf("%s: %s %s -->", warningMarkerPrefix, strings.ToLower(label), reason)
}

// gitHubWebFlowLogin is GitHub's generic committer account for commits created through its web UI
// or API (e.g. renovate's and federated-github-access's). It is always accepted as a committer.
const gitHubWebFlowLogin = "web-flow"

// manualApprovalText only appears in the approve plugin's notification when the `approved` label
// was added manually. Keep it in sync with the approve plugin's notification template:
// https://github.com/kubernetes-sigs/prow/blob/main/pkg/plugins/approve/approvers/owners.go
var (
	approvalNotifierPrefix = "[" + strings.ToUpper(approvers.ApprovalNotificationName) + "]"
	manualApprovalText     = "Approval requirements bypassed by manually added approval."
)

type githubClient interface {
	CreateComment(org, repo string, number int, comment string) error
	DeleteComment(org, repo string, id int) error
	FindIssuesWithOrg(org, query, sort string, asc bool) ([]github.Issue, error)
	ListIssueComments(org, repo string, number int) ([]github.IssueComment, error)
	ListIssueEvents(org, repo string, number int) ([]github.ListedIssueEvent, error)
	ListPullRequestCommits(org, repo string, number int) ([]github.RepositoryCommit, error)
	RemoveLabel(org, repo string, number int, label string) error
	TeamBySlugHasMember(org, teamSlug, memberLogin string) (bool, error)
}

// HelpProvider constructs the pluginhelp.PluginHelp for this plugin.
func HelpProvider(_ []config.OrgRepo) (*pluginhelp.PluginHelp, error) {
	pluginHelp := &pluginhelp.PluginHelp{
		Description: fmt.Sprintf(`The %s plugin enforces that the %q and %q labels, as well as any label configured under `+
			"`label.restricted_labels`"+`, can only be added by the Prow user (the GitHub App this plugin runs as). `+
			`For restricted labels, the users and teams listed in `+"`allowed_users`/`allowed_teams`"+` are allowed too. `+
			`When anyone else adds such a label, the plugin removes it again and posts a comment (at most one per label) explaining that `+
			`manually setting these labels is not allowed in this GitHub organization. For the %q label it additionally `+
			`removes the manual-approval notification posted by the approve plugin. `+
			`A `+"`label.restricted_labels`"+` label is furthermore only allowed to stand while every commit in the pull request was `+
			`contributed by a user allowed to set it; if such a pull request contains, or receives via a push, a commit by anyone `+
			`else, the plugin removes the label so the change goes through the regular review process.`,
			pluginName, labels.Approved, labels.LGTM, labels.Approved),
	}
	return pluginHelp, nil
}

// Server implements http.Handler. It validates incoming GitHub webhooks and then enforces
// that protected labels are only set by allowed users.
type Server struct {
	tokenGenerator func() []byte
	ghc            githubClient
	log            *logrus.Entry

	// configAgent provides live access to the plugins configuration (restricted_labels).
	configAgent *plugins.ConfigAgent
	// botUserChecker reports whether a login is the Prow user this plugin runs as. It already
	// handles the "[bot]" suffix that GitHub Apps carry.
	botUserChecker func(candidate string) bool

	// allowedContributors are GitHub logins (lowercased) always treated as allowed commit
	// contributors by the restricted-label commit rule, in addition to each label's configured
	// allowed_users and allowed_teams. It does NOT grant the right to set a label manually. This
	// covers bots that legitimately add commits to a pull request without being label setters, e.g.
	// an automation bot that reformats or tidies the commits of another bot's pull request.
	allowedContributors sets.Set[string]

	// lastReconcile is the start time of the last successful reconciliation. It is only accessed
	// by the single reconciliation goroutine. The next pass only fetches events for pull requests
	// updated since then.
	lastReconcile time.Time
	// lastConfigFingerprint is the plugin-relevant config seen during the last reconciliation.
	// When it changes, the next pass resets lastReconcile and reconciles every pull request.
	lastConfigFingerprint string
}

// ServeHTTP validates an incoming webhook and handles it.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	eventType, eventGUID, payload, ok, _ := github.ValidateWebhook(w, r, s.tokenGenerator)
	if !ok {
		return
	}
	fmt.Fprint(w, "Event received. Have a nice day.")

	if err := s.handleEvent(eventType, eventGUID, payload); err != nil {
		s.log.WithError(err).Error("Error parsing event.")
	}
}

func (s *Server) handleEvent(eventType, eventGUID string, payload []byte) error {
	l := s.log.WithFields(logrus.Fields{
		"event-type":     eventType,
		github.EventGUID: eventGUID,
	})
	switch eventType {
	case "pull_request":
		var pre github.PullRequestEvent
		if err := json.Unmarshal(payload, &pre); err != nil {
			return err
		}
		go func() {
			if err := s.handlePullRequest(l, pre); err != nil {
				l.WithError(err).Info("Error handling pull_request event.")
			}
		}()
	default:
		l.Debugf("received an event of type %q but didn't ask for it", eventType)
	}
	return nil
}

// handlePullRequest dispatches the pull request actions the plugin acts on.
func (s *Server) handlePullRequest(l *logrus.Entry, pre github.PullRequestEvent) error {
	switch pre.Action {
	case github.PullRequestActionLabeled:
		return s.handleLabeled(l, pre)
	case github.PullRequestActionSynchronize:
		return s.handleSynchronize(l, pre)
	default:
		return nil
	}
}

// handleLabeled removes the added label if the actor may not set it and, for a restricted label
// that stands, removes it as well if the pull request contains a commit by a disallowed user.
func (s *Server) handleLabeled(l *logrus.Entry, pre github.PullRequestEvent) error {
	var (
		org    = pre.Repo.Owner.Login
		repo   = pre.Repo.Name
		number = pre.Number
	)
	log := l.WithFields(logrus.Fields{
		github.OrgLogField:  org,
		github.RepoLogField: repo,
		github.PrLogField:   number,
		"label":             pre.Label.Name,
		"user":              pre.Sender.Login,
	})

	removed, err := s.enforceLabel(log, org, repo, number, pre.Label.Name, pre.Sender.Login)
	if err != nil {
		return err
	}
	if removed {
		return nil
	}

	// If the label is restricted, remove it when the pull request already contains a commit by a user not allowed to set it.
	restrictedLabel, ok := s.configAgent.Config().Label.RestrictedLabelsFor(org, repo)[strings.ToLower(pre.Label.Name)]
	if !ok {
		return nil
	}
	commits, err := s.ghc.ListPullRequestCommits(org, repo, number)
	if err != nil {
		return fmt.Errorf("failed to list commits for %s/%s#%d: %w", org, repo, number, err)
	}
	return s.enforceAllowedContributors(log, org, repo, number, pre.Label.Name, restrictedLabel, commits)
}

// handleSynchronize removes every restricted label a pull request carries once it contains a
// commit by a user not allowed to set that label, e.g. after a push adding one. `approved` and
// `lgtm` are left to the upstream approve and lgtm plugins, which already drop them on new commits.
func (s *Server) handleSynchronize(l *logrus.Entry, pre github.PullRequestEvent) error {
	var (
		org    = pre.Repo.Owner.Login
		repo   = pre.Repo.Name
		number = pre.Number
	)

	restrictedLabels := s.configAgent.Config().Label.RestrictedLabelsFor(org, repo)
	if len(restrictedLabels) == 0 {
		return nil
	}

	presentRestrictedLabels := map[string]plugins.RestrictedLabel{}
	for _, prLabel := range pre.PullRequest.Labels {
		if restrictedLabel, ok := restrictedLabels[strings.ToLower(prLabel.Name)]; ok {
			presentRestrictedLabels[prLabel.Name] = restrictedLabel
		}
	}
	if len(presentRestrictedLabels) == 0 {
		return nil
	}

	commits, err := s.ghc.ListPullRequestCommits(org, repo, number)
	if err != nil {
		return fmt.Errorf("failed to list commits for %s/%s#%d: %w", org, repo, number, err)
	}

	var errs []error
	for name, restrictedLabel := range presentRestrictedLabels {
		log := l.WithFields(logrus.Fields{
			github.OrgLogField:  org,
			github.RepoLogField: repo,
			github.PrLogField:   number,
			"label":             name,
		})
		if err := s.enforceAllowedContributors(log, org, repo, number, name, restrictedLabel, commits); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.NewAggregate(errs)
}

// enforceAllowedContributors removes the restricted label if any commit was contributed by a user
// not allowed to set it. Otherwise, such a user could route their change through the automated
// process the label grants (e.g. `skip-review` auto-merges without review).
func (s *Server) enforceAllowedContributors(log *logrus.Entry, org, repo string, number int, labelName string, restrictedLabel plugins.RestrictedLabel, commits []github.RepositoryCommit) error {
	contributor, disallowed, err := s.disallowedCommitContributor(org, restrictedLabel, commits)
	if err != nil {
		return fmt.Errorf("failed to determine commit contributors for %s/%s#%d: %w", org, repo, number, err)
	}
	if !disallowed {
		return nil
	}

	log.Infof("Removing restricted label %q from %s/%s#%d because the pull request contains a commit by %q who is not allowed to set it.", labelName, org, repo, number, contributor)
	if err := s.ghc.RemoveLabel(org, repo, number, labelName); err != nil {
		return fmt.Errorf("failed to remove label %q: %w", labelName, err)
	}
	return s.postWarning(log, org, repo, number, labelName, warningReasonCommitContributor, commitRemovalWarning(contributor, strings.ToLower(labelName)))
}

// disallowedCommitContributor returns the login of the first commit contributor not allowed to set
// the restricted label, and whether one was found. Both the author and the committer must be
// allowed, except that `web-flow` is accepted as a committer when the commit carries a verified
// GitHub signature: `web-flow` is GitHub's generic account for commits created through its web
// interface or API, and those are signed by GitHub, so requiring the signature rejects a commit
// whose committer was merely set to `web-flow` locally. A commit GitHub cannot attribute to an
// account (an empty author or committer login) is counted as disallowed, with an empty login
// returned, as it cannot be attributed to an allowed one.
func (s *Server) disallowedCommitContributor(org string, restrictedLabel plugins.RestrictedLabel, commits []github.RepositoryCommit) (string, bool, error) {
	for _, commit := range commits {
		if commit.Author.Login == "" || commit.Committer.Login == "" {
			return "", true, nil
		}

		allowed, err := s.contributorAllowed(org, restrictedLabel, commit.Author.Login)
		if err != nil {
			return "", false, err
		}
		if !allowed {
			return commit.Author.Login, true, nil
		}

		// The GitHub web-flow account is accepted as a committer only when the commit is signed by
		// GitHub, which a locally-forged web-flow committer cannot produce.
		if commit.Committer.Login == gitHubWebFlowLogin {
			if verification := commit.Commit.Verification; verification != nil && verification.Verified {
				continue
			}
			return commit.Author.Login, true, nil
		}
		allowed, err = s.contributorAllowed(org, restrictedLabel, commit.Committer.Login)
		if err != nil {
			return "", false, err
		}
		if !allowed {
			return commit.Committer.Login, true, nil
		}
	}
	return "", false, nil
}

// contributorAllowed reports whether the login is the Prow user, a globally allowed contributor, or
// allowed to set the restricted label. The allowed-contributors list only applies here (the commit
// rule), not to setting a label manually.
func (s *Server) contributorAllowed(org string, restrictedLabel plugins.RestrictedLabel, login string) (bool, error) {
	if s.botUserChecker(login) {
		return true, nil
	}
	if s.allowedContributors.Has(strings.ToLower(login)) {
		return true, nil
	}
	return s.userAllowedForRestrictedLabel(org, restrictedLabel, login)
}

// commitRemovalWarning is the comment posted when a restricted label is removed over a commit by a
// disallowed contributor. An empty login (unresolvable account) is described generically.
func commitRemovalWarning(login, label string) string {
	contributor := "a user who is not allowed to set it"
	if login != "" {
		contributor = fmt.Sprintf("@%s, who is not allowed to set it", login)
	}
	return fmt.Sprintf(
		"The `%s` label has been removed because this pull request contains a commit by %s. "+
			"This stops the automated process this label enables; the pull request now has to go through the regular review process.",
		label, contributor)
}

// enforceLabel removes labelName if it is protected and actor may not set it, dropping the approve
// plugin's manual-approval notification (for `approved`) and posting a warning. It reports whether
// the label was removed and is idempotent, so the webhook and reconciliation can both call it.
func (s *Server) enforceLabel(log *logrus.Entry, org, repo string, number int, labelName, actor string) (removed bool, err error) {
	label := strings.ToLower(labelName)

	allowed, err := s.isLabelAllowed(org, repo, label, actor)
	if err != nil {
		return false, fmt.Errorf("failed to determine whether %q may set label %q: %w", actor, label, err)
	}
	if allowed {
		return false, nil
	}

	log.Infof("Removing label %q that was added to %s/%s#%d by %q who is not allowed to set it.", labelName, org, repo, number, actor)
	if err := s.ghc.RemoveLabel(org, repo, number, labelName); err != nil {
		return false, fmt.Errorf("failed to remove label %q: %w", labelName, err)
	}

	// The approve plugin reacts to a manually added `approved` label by posting a
	// notification that approval requirements were bypassed. Remove it if present.
	if label == labels.Approved {
		if err := s.removeManualApprovalMessage(log, org, repo, number); err != nil {
			return true, err
		}
	}

	return true, s.postWarning(log, org, repo, number, labelName, warningReasonManualLabel, fmt.Sprintf(
		"@%s the `%s` label cannot be added manually in the `%s` GitHub organization. It has been removed again.\n\n"+
			"Please use the `%s` Prow command.",
		actor, label, org, prowCommandFor(label)))
}

// isLabelAllowed reports whether the user may set the label. The Prow user may set any label, and any
// user may set an unprotected one. `approved` and `lgtm` may only be set by the Prow user; other
// restricted labels additionally allow their configured allowed_users and allowed_teams.
func (s *Server) isLabelAllowed(org, repo, label, user string) (bool, error) {
	if s.botUserChecker(user) {
		return true, nil
	}

	if label == labels.Approved || label == labels.LGTM {
		return false, nil
	}

	restrictedLabels := s.configAgent.Config().Label.RestrictedLabelsFor(org, repo)
	restrictedLabel, isRestricted := restrictedLabels[label]
	if !isRestricted {
		return true, nil
	}

	return s.userAllowedForRestrictedLabel(org, restrictedLabel, user)
}

// userAllowedForRestrictedLabel reports whether the user may set the given restricted label, i.e.
// is listed in its allowed_users or is a member of one of its allowed_teams.
func (s *Server) userAllowedForRestrictedLabel(org string, restrictedLabel plugins.RestrictedLabel, user string) (bool, error) {
	for _, allowedUser := range restrictedLabel.AllowedUsers {
		if strings.EqualFold(allowedUser, user) {
			return true, nil
		}
	}
	for _, team := range restrictedLabel.AllowedTeams {
		isMember, err := s.ghc.TeamBySlugHasMember(org, team, user)
		if err != nil {
			return false, err
		}
		if isMember {
			return true, nil
		}
	}
	return false, nil
}

// removeManualApprovalMessage deletes the approve plugin's manual-approval notification
// comment, if present. This is best-effort: the approve plugin reacts to the same label event
// as this plugin, so the comment may not exist yet when this runs.
func (s *Server) removeManualApprovalMessage(log *logrus.Entry, org, repo string, number int) error {
	comments, err := s.ghc.ListIssueComments(org, repo, number)
	if err != nil {
		return fmt.Errorf("failed to list comments: %w", err)
	}
	for _, comment := range comments {
		if !s.botUserChecker(comment.User.Login) {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(comment.Body), approvalNotifierPrefix) && strings.Contains(comment.Body, manualApprovalText) {
			if err := s.ghc.DeleteComment(org, repo, comment.ID); err != nil {
				return fmt.Errorf("failed to delete manual approval notification %d: %w", comment.ID, err)
			}
			log.Info("Deleted manual approval notification.")
		}
	}
	return nil
}

// postWarning removes any previous warning this plugin posted for the same label and reason and
// posts a fresh one with the given message, keeping at most one such warning on the pull request.
func (s *Server) postWarning(log *logrus.Entry, org, repo string, number int, label, reason, message string) error {
	marker := warningMarker(label, reason)
	comments, err := s.ghc.ListIssueComments(org, repo, number)
	if err != nil {
		return fmt.Errorf("failed to list comments: %w", err)
	}
	for _, comment := range comments {
		if s.botUserChecker(comment.User.Login) && strings.Contains(comment.Body, marker) {
			if err := s.ghc.DeleteComment(org, repo, comment.ID); err != nil {
				return fmt.Errorf("failed to delete previous warning %d: %w", comment.ID, err)
			}
		}
	}

	if err := s.ghc.CreateComment(org, repo, number, message+"\n"+marker); err != nil {
		return fmt.Errorf("failed to create warning comment: %w", err)
	}
	log.Info("Posted warning comment for protected label.")
	return nil
}

// prowCommandFor returns the Prow command a user should use to request the given label instead
// of adding it manually.
func prowCommandFor(label string) string {
	switch strings.ToLower(label) {
	case labels.Approved:
		return "/approve"
	case labels.LGTM:
		return "/lgtm"
	default:
		return "/label " + label
	}
}
