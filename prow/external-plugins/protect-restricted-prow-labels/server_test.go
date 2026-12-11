// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/github/fakegithub"
	"sigs.k8s.io/prow/pkg/plugins"
)

const (
	testOrg    = "gardener"
	testRepo   = "gardener"
	testNumber = 1
	testTeam   = "maintainers"

	// manualApprovalNotification mimics the notification the upstream approve plugin posts when
	// the "approved" label is added manually.
	manualApprovalNotification = "[APPROVALNOTIFIER] This PR is **APPROVED**\n\n" +
		"Approval requirements bypassed by manually added approval.\n\n" +
		"This pull-request has been approved by:"
)

func countWarnings(comments []github.IssueComment) int {
	count := 0
	for _, comment := range comments {
		if strings.Contains(comment.Body, warningMarkerPrefix) {
			count++
		}
	}
	return count
}

func warningBody(comments []github.IssueComment) string {
	for _, comment := range comments {
		if strings.Contains(comment.Body, warningMarkerPrefix) {
			return comment.Body
		}
	}
	return ""
}

func hasManualApprovalNotification(comments []github.IssueComment) bool {
	for _, comment := range comments {
		if strings.HasPrefix(comment.Body, "[APPROVALNOTIFIER]") && strings.Contains(comment.Body, "Approval requirements bypassed by manually added approval.") {
			return true
		}
	}
	return false
}

// commitBy returns a commit authored and committed by the given login. An empty login means GitHub
// could not attribute the commit to an account.
func commitBy(login string) github.RepositoryCommit {
	return github.RepositoryCommit{
		Author:    github.User{Login: login},
		Committer: github.User{Login: login},
	}
}

// commitAuthoredBy returns a commit whose GitHub author and committer are distinct logins, e.g. a
// commit created through GitHub, which carries the web-flow account as committer.
func commitAuthoredBy(author, committer string) github.RepositoryCommit {
	return github.RepositoryCommit{
		Author:    github.User{Login: author},
		Committer: github.User{Login: committer},
	}
}

// webFlowCommit returns a commit authored by author and committed by GitHub's web-flow account with
// a verified GitHub signature, as renovate's and federated-github-access's commits look.
func webFlowCommit(author string) github.RepositoryCommit {
	commit := commitAuthoredBy(author, gitHubWebFlowLogin)
	commit.Commit.Verification = &github.SignatureVerification{Verified: true}
	return commit
}

var _ = Describe("Server", func() {
	Describe("#handlePullRequest", func() {
		var (
			fakeGithub *fakegithub.FakeClient
			server     *Server
		)

		BeforeEach(func() {
			fakeGithub = fakegithub.NewFakeClient()

			configAgent := &plugins.ConfigAgent{}
			configAgent.Set(&plugins.Configuration{
				Label: plugins.Label{
					RestrictedLabels: map[string][]plugins.RestrictedLabel{
						testOrg: {
							{
								Label:        "skip-review",
								AllowedUsers: []string{"renovate[bot]"},
								AllowedTeams: []string{testTeam},
							},
						},
					},
				},
			})

			botUserChecker, err := fakeGithub.BotUserChecker()
			Expect(err).NotTo(HaveOccurred())

			server = &Server{
				ghc:                 fakeGithub,
				log:                 logrus.NewEntry(logrus.StandardLogger()),
				configAgent:         configAgent,
				botUserChecker:      botUserChecker,
				allowedContributors: sets.New("trusted-contributor[bot]"),
			}
		})

		type testCase struct {
			action       github.PullRequestEventAction
			label        string
			prLabels     []string
			user         string
			commits      []github.RepositoryCommit
			seedComments []github.IssueComment
			teamMembers  []string

			expectLabelRemoved         bool
			expectWarnings             int
			expectNotificationDeletion bool
			expectCommand              string
		}

		DescribeTable("enforcing that protected labels are only set by allowed users",
			func(tc testCase) {
				if len(tc.seedComments) > 0 {
					fakeGithub.IssueComments[testNumber] = append([]github.IssueComment{}, tc.seedComments...)
					for _, comment := range tc.seedComments {
						if comment.ID > fakeGithub.IssueCommentID {
							fakeGithub.IssueCommentID = comment.ID
						}
					}
				}

				if len(tc.teamMembers) > 0 {
					fakeGithub.Teams = map[string]map[string]fakegithub.TeamWithMembers{
						testOrg: {testTeam: {Members: sets.New(tc.teamMembers...)}},
					}
				}

				action := tc.action
				if action == "" {
					action = github.PullRequestActionLabeled
				}
				event := github.PullRequestEvent{
					Action: action,
					Number: testNumber,
					Repo:   github.Repo{Owner: github.User{Login: testOrg}, Name: testRepo},
					Label:  github.Label{Name: tc.label},
					Sender: github.User{Login: tc.user},
				}
				for _, name := range tc.prLabels {
					event.PullRequest.Labels = append(event.PullRequest.Labels, github.Label{Name: name})
				}
				if len(tc.commits) > 0 {
					fakeGithub.CommitMap[testOrg+"/"+testRepo+"#1"] = tc.commits
				}

				Expect(server.handlePullRequest(server.log, event)).To(Succeed())

				if tc.expectLabelRemoved {
					Expect(fakeGithub.IssueLabelsRemoved).To(ConsistOf(testOrg + "/" + testRepo + "#1:" + tc.label))
				} else {
					Expect(fakeGithub.IssueLabelsRemoved).To(BeEmpty())
				}

				Expect(countWarnings(fakeGithub.IssueComments[testNumber])).To(Equal(tc.expectWarnings), "number of warning comments")

				if tc.expectCommand != "" {
					Expect(warningBody(fakeGithub.IssueComments[testNumber])).To(ContainSubstring("`"+tc.expectCommand+"`"), "warning should suggest the Prow command")
				}

				if tc.expectNotificationDeletion {
					Expect(hasManualApprovalNotification(fakeGithub.IssueComments[testNumber])).To(BeFalse(), "manual approval notification should be deleted")
				}
			},

			Entry("removes approved label added by a non-prow user and deletes the manual approval notification", testCase{
				label:                      "approved",
				user:                       "mallory",
				seedComments:               []github.IssueComment{{ID: 1, Body: manualApprovalNotification, User: github.User{Login: fakegithub.Bot}}},
				expectLabelRemoved:         true,
				expectWarnings:             1,
				expectNotificationDeletion: true,
				expectCommand:              "/approve",
			}),
			Entry("removes lgtm label added by a non-prow user", testCase{
				label:              "lgtm",
				user:               "mallory",
				expectLabelRemoved: true,
				expectWarnings:     1,
				expectCommand:      "/lgtm",
			}),
			Entry("keeps approved label added by the prow user", testCase{
				label:              "approved",
				user:               fakegithub.Bot + "[bot]",
				seedComments:       []github.IssueComment{{ID: 1, Body: manualApprovalNotification, User: github.User{Login: fakegithub.Bot}}},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("keeps lgtm label added by the prow user", testCase{
				label:              "lgtm",
				user:               fakegithub.Bot + "[bot]",
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("keeps restricted label added by an allowed user", testCase{
				label:              "skip-review",
				user:               "renovate[bot]",
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("keeps restricted label added by a member of an allowed team", testCase{
				label:              "skip-review",
				user:               "alice",
				teamMembers:        []string{"alice"},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("removes restricted label added by a disallowed user", testCase{
				label:              "skip-review",
				user:               "mallory",
				expectLabelRemoved: true,
				expectWarnings:     1,
				expectCommand:      "/label skip-review",
			}),
			Entry("removes a restricted label added by an allowed user when the pull request contains a disallowed commit", testCase{
				label:              "skip-review",
				user:               "renovate[bot]",
				commits:            []github.RepositoryCommit{commitBy("renovate[bot]"), commitBy("mallory")},
				expectLabelRemoved: true,
				expectWarnings:     1,
			}),
			Entry("keeps a restricted label when all commits are by allowed contributors", testCase{
				label:              "skip-review",
				user:               "renovate[bot]",
				commits:            []github.RepositoryCommit{commitBy("renovate[bot]"), commitBy(fakegithub.Bot + "[bot]")},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("keeps a restricted label when a commit by an allowed author was committed by GitHub", testCase{
				label:              "skip-review",
				user:               "renovate[bot]",
				commits:            []github.RepositoryCommit{webFlowCommit("renovate[bot]")},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("removes a restricted label when a web-flow committed commit is not GitHub-signed", testCase{
				// The committer is web-flow but the commit carries no verified GitHub signature, so the
				// committer was likely forged locally.
				label:              "skip-review",
				user:               "renovate[bot]",
				commits:            []github.RepositoryCommit{commitAuthoredBy("renovate[bot]", "web-flow")},
				expectLabelRemoved: true,
				expectWarnings:     1,
			}),
			Entry("removes a restricted label when a commit's committer is a disallowed account", testCase{
				// The author is allowed, but the committer is neither an allowed contributor nor
				// GitHub's web-flow account.
				label:              "skip-review",
				user:               "renovate[bot]",
				commits:            []github.RepositoryCommit{commitAuthoredBy("renovate[bot]", "mallory")},
				expectLabelRemoved: true,
				expectWarnings:     1,
			}),
			Entry("keeps a restricted label when a commit is authored by a globally allowed contributor", testCase{
				label:              "skip-review",
				user:               "renovate[bot]",
				commits:            []github.RepositoryCommit{commitBy("renovate[bot]"), commitBy("trusted-contributor[bot]")},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("removes a restricted label that a globally allowed contributor added manually", testCase{
				// trusted-contributor[bot] is an allowed contributor (commits) but not an allowed_user,
				// so it may not set the label itself.
				label:              "skip-review",
				user:               "trusted-contributor[bot]",
				expectLabelRemoved: true,
				expectWarnings:     1,
				expectCommand:      "/label skip-review",
			}),
			Entry("ignores an unprotected label", testCase{
				label:              "kind/bug",
				user:               "mallory",
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("replaces a previous warning for the same label", testCase{
				label:              "approved",
				user:               "mallory",
				seedComments:       []github.IssueComment{{ID: 1, Body: "@mallory an old warning\n" + warningMarker("approved", warningReasonManualLabel), User: github.User{Login: fakegithub.Bot}}},
				expectLabelRemoved: true,
				expectWarnings:     1,
			}),
			Entry("keeps a previous warning for a different label", testCase{
				label:              "approved",
				user:               "mallory",
				seedComments:       []github.IssueComment{{ID: 1, Body: "@mallory an old warning\n" + warningMarker("lgtm", warningReasonManualLabel), User: github.User{Login: fakegithub.Bot}}},
				expectLabelRemoved: true,
				expectWarnings:     2,
			}),
			Entry("ignores non-labeled actions", testCase{
				action:             github.PullRequestActionOpened,
				label:              "approved",
				user:               "mallory",
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),

			Entry("removes a restricted label on push when the pull request contains a disallowed commit", testCase{
				action:             github.PullRequestActionSynchronize,
				label:              "skip-review",
				prLabels:           []string{"skip-review"},
				commits:            []github.RepositoryCommit{commitBy("renovate[bot]"), commitBy("mallory")},
				expectLabelRemoved: true,
				expectWarnings:     1,
			}),
			Entry("keeps an existing manual-label warning when posting a commit-contributor warning for the same label", testCase{
				action:             github.PullRequestActionSynchronize,
				label:              "skip-review",
				prLabels:           []string{"skip-review"},
				commits:            []github.RepositoryCommit{commitBy("mallory")},
				seedComments:       []github.IssueComment{{ID: 1, Body: "@mallory an old warning\n" + warningMarker("skip-review", warningReasonManualLabel), User: github.User{Login: fakegithub.Bot}}},
				expectLabelRemoved: true,
				expectWarnings:     2,
			}),
			Entry("removes a restricted label on push when a commit cannot be attributed to a GitHub account", testCase{
				action:             github.PullRequestActionSynchronize,
				label:              "skip-review",
				prLabels:           []string{"skip-review"},
				commits:            []github.RepositoryCommit{commitBy("")},
				expectLabelRemoved: true,
				expectWarnings:     1,
			}),
			Entry("keeps a restricted label on push when all commits are by an allowed user", testCase{
				action:             github.PullRequestActionSynchronize,
				prLabels:           []string{"skip-review"},
				commits:            []github.RepositoryCommit{commitBy("renovate[bot]")},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("keeps a restricted label on push when a commit by an allowed author was committed by GitHub", testCase{
				action:             github.PullRequestActionSynchronize,
				prLabels:           []string{"skip-review"},
				commits:            []github.RepositoryCommit{webFlowCommit("renovate[bot]")},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("keeps a restricted label on push when all commits are by a member of an allowed team", testCase{
				action:             github.PullRequestActionSynchronize,
				prLabels:           []string{"skip-review"},
				commits:            []github.RepositoryCommit{commitBy("alice")},
				teamMembers:        []string{"alice"},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("keeps a restricted label on push when all commits are by the prow user", testCase{
				action:             github.PullRequestActionSynchronize,
				prLabels:           []string{"skip-review"},
				commits:            []github.RepositoryCommit{commitBy(fakegithub.Bot + "[bot]")},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("leaves approved and lgtm labels to the approve and lgtm plugins on push", testCase{
				action:             github.PullRequestActionSynchronize,
				prLabels:           []string{"approved", "lgtm"},
				commits:            []github.RepositoryCommit{commitBy("mallory")},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
			Entry("ignores unprotected labels on push", testCase{
				action:             github.PullRequestActionSynchronize,
				prLabels:           []string{"kind/bug"},
				commits:            []github.RepositoryCommit{commitBy("mallory")},
				expectLabelRemoved: false,
				expectWarnings:     0,
			}),
		)
	})
})
