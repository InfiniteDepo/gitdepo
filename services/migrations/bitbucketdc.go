// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package migrations

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	base "forgejo.org/modules/migration"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/services/migrations/allowlist"

	"golang.org/x/time/rate"
)

var (
	_ base.Downloader        = &BitbucketDataCenterDownloader{}
	_ base.DownloaderFactory = &BitbucketDataCenterDownloaderFactory{}

	errBitbucketNotFound = errors.New("bitbucket resource not found")
	// errBitbucketDenied is a 401 or 403: the token lacks the permission (e.g. Bitbucket's admin API)
	errBitbucketDenied = errors.New("bitbucket refused the token")
)

func init() {
	RegisterDownloaderFactory(&BitbucketDataCenterDownloaderFactory{})
}

// BitbucketDataCenterDownloaderFactory defines a downloader factory
type BitbucketDataCenterDownloaderFactory struct{}

// New returns a downloader related to this factory according MigrateOptions
func (f *BitbucketDataCenterDownloaderFactory) New(ctx context.Context, opts base.MigrateOptions) (base.Downloader, error) {
	u, err := url.Parse(opts.CloneAddr)
	if err != nil {
		return nil, err
	}

	baseURL, project, repoSlug, err := parseBitbucketDataCenterURL(u)
	if err != nil {
		return nil, err
	}

	log.Trace("Create Bitbucket Data Center downloader. BaseURL: %s Project: %s Repo: %s", baseURL, project, repoSlug)
	return newBitbucketDataCenterDownloader(ctx, baseURL, project, repoSlug, opts.AuthToken), nil
}

// GitServiceType returns the type of git service.
func (f *BitbucketDataCenterDownloaderFactory) GitServiceType() structs.GitServiceType {
	return structs.BitbucketDataCenterService
}

// parseBitbucketDataCenterURL extracts the REST base URL, project key and repo slug from a Bitbucket clone URL: [context]/scm/{project}/{slug}.git
func parseBitbucketDataCenterURL(u *url.URL) (baseURL *url.URL, project, repoSlug string, err error) {
	ctxPath, after, ok := strings.Cut("/"+strings.Trim(u.Path, "/"), "/scm/")
	fields := strings.SplitN(strings.Trim(after, "/"), "/", 2)
	if !ok || len(fields) != 2 {
		return nil, "", "", fmt.Errorf("invalid Bitbucket clone path, expected …/scm/{project}/{repository}: %s", u.Path)
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host, Path: ctxPath}, fields[0], strings.TrimSuffix(fields[1], ".git"), nil
}

// BitbucketDataCenterDownloader implements Downloader for Bitbucket Data Center / Server.
type BitbucketDataCenterDownloader struct {
	base.NullDownloader
	ctx      context.Context
	client   *http.Client
	baseURL  *url.URL
	project  string
	repoSlug string
	token    string
	limiter  *rate.Limiter // of the run, shared by its downloaders; nil for none
	// Bitbucket pages by offset: GetPullRequests is called with sequential pages and starts each one half the
	// previous page (as served: the server may cap the limit) before its nextPageStart, so a pull request deleted in
	// Bitbucket meanwhile doesn't shift one out of reach. prListed, the highest ID handed out, drops the pull
	// requests read twice.
	prNextPageStart int
	prOverlap       int
	prListed        int64
	// the Date of the first and the latest answer of the server, for the pull request cursor (bitbucketListedSince)
	firstDate, lastDate time.Time
}

// bitbucketCursorMargin is how far before the server's time a listing starts the pull request cursor: a change the
// server dated a little before it answered is read again.
const bitbucketCursorMargin = time.Minute

// bitbucketListedSince returns the pull request cursor (Bitbucket ms) of a listing the server answered at date: every
// pull request changed after it has a later updatedDate. Without a Date it is the local time; re-reading a pull
// request that didn't change writes nothing.
func bitbucketListedSince(date time.Time) int64 {
	if date.IsZero() {
		date = time.Now()
	}
	return date.Add(-bitbucketCursorMargin).UnixMilli()
}

type bitbucketUser struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	EmailAddress string `json:"emailAddress"`
}

type bitbucketCloneLinks struct {
	Clone []struct {
		Href string `json:"href"`
		Name string `json:"name"`
	} `json:"clone"`
}

// httpURL returns the http(s) clone link; empty when HTTP(S) SCM hosting is disabled.
func (l bitbucketCloneLinks) httpURL() string {
	for _, c := range l.Clone {
		if c.Name == "http" || c.Name == "https" {
			return c.Href
		}
	}
	return ""
}

type bitbucketRef struct {
	DisplayID    string `json:"displayId"`
	LatestCommit string `json:"latestCommit"`
	Repository   struct {
		Slug    string `json:"slug"`
		Project struct {
			Key string `json:"key"`
		} `json:"project"`
		Links bitbucketCloneLinks `json:"links"`
	} `json:"repository"`
}

// newBitbucketDataCenterDownloader creates a Bitbucket Data Center downloader.
func newBitbucketDataCenterDownloader(ctx context.Context, baseURL *url.URL, project, repoSlug, token string) *BitbucketDataCenterDownloader {
	client := allowlist.NewMigrationHTTPClient()
	// a redirect may not leave the server's origin, nor downgrade https to http
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != baseURL.Scheme || req.URL.Host != baseURL.Host {
			return errors.New("redirect off the Bitbucket server refused")
		}
		if len(via) >= 10 { // Go's own limit, which a CheckRedirect replaces
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &BitbucketDataCenterDownloader{
		ctx:      ctx,
		client:   client,
		baseURL:  baseURL,
		project:  project,
		repoSlug: repoSlug,
		token:    token,
		limiter:  bitbucketLimiterFrom(ctx),
	}
}

// BitbucketDefaultRequestsPerSecond is the request rate of an import when its options set none.
var BitbucketDefaultRequestsPerSecond = 10.0

type bitbucketLimiterKey struct{}

// withBitbucketLimiter makes every downloader created with the context share one token bucket of requests per second.
func withBitbucketLimiter(ctx context.Context, perSecond float64) context.Context {
	return context.WithValue(ctx, bitbucketLimiterKey{}, rate.NewLimiter(rate.Limit(perSecond), 1))
}

func bitbucketLimiterFrom(ctx context.Context) *rate.Limiter {
	l, _ := ctx.Value(bitbucketLimiterKey{}).(*rate.Limiter)
	return l
}

// wait takes a token of the run's request rate; it returns early with the context's error.
func (d *BitbucketDataCenterDownloader) wait() error {
	if d.limiter == nil {
		return nil
	}
	return d.limiter.Wait(d.ctx)
}

// SetContext set context
func (d *BitbucketDataCenterDownloader) SetContext(ctx context.Context) {
	d.ctx = ctx
}

// String implements Stringer
func (d *BitbucketDataCenterDownloader) String() string {
	return fmt.Sprintf("migration from Bitbucket Data Center server %s %s/%s", d.baseURL, d.project, d.repoSlug)
}

func (d *BitbucketDataCenterDownloader) LogString() string {
	if d == nil {
		return "<BitbucketDataCenterDownloader nil>"
	}
	return fmt.Sprintf("<BitbucketDataCenterDownloader %s %s/%s>", d.baseURL, d.project, d.repoSlug)
}

// FormatCloneURL injects credentials into the clone URL. A token goes in only for a pull mirror or LFS, which keep
// using the URL (stored mirror address, LFS endpoint): as the Basic-auth password, with the account username for user
// tokens or "x-token-auth" for project/repository tokens, which Bitbucket 10 accepts only when the server allows
// token Basic authentication. A plain import sends the token as a bearer instead (MigrateRepositoryGitData).
func (d *BitbucketDataCenterDownloader) FormatCloneURL(opts base.MigrateOptions, remoteAddr string) (string, error) {
	u, err := url.Parse(remoteAddr)
	if err != nil {
		return "", err
	}
	if opts.AuthToken != "" {
		if opts.Mirror || opts.LFS {
			user := opts.AuthUsername
			if user == "" {
				user = "x-token-auth"
			}
			u.User = url.UserPassword(user, opts.AuthToken)
		}
	} else if opts.AuthUsername != "" {
		u.User = url.UserPassword(opts.AuthUsername, opts.AuthPassword)
	}
	return u.String(), nil
}

// cloneURL returns the HTTP clone URL of a repository of the server, or "" for a key or slug that isn't a plain name.
func (d *BitbucketDataCenterDownloader) cloneURL(key, slug string) string {
	if !repo_model.IsValidBitbucketName(key) || !repo_model.IsValidBitbucketName(slug) {
		return ""
	}
	return d.baseURL.JoinPath("scm", strings.ToLower(key), slug+".git").String()
}

// maxBitbucketPages caps the pages read from one paged list.
const maxBitbucketPages = 1000

// callAPIPaged reads every page of a paged list of the REST API into values; query adds parameters to each request.
func callAPIPaged[T any](d *BitbucketDataCenterDownloader, endpoint string, query ...url.Values) ([]T, error) {
	var values []T
	start := 0
	params := url.Values{}
	for _, q := range query {
		maps.Copy(params, q)
	}
	for range maxBitbucketPages {
		var page struct {
			Values        []T  `json:"values"`
			IsLastPage    bool `json:"isLastPage"`
			NextPageStart int  `json:"nextPageStart"`
		}
		params.Set("start", strconv.Itoa(start))
		params.Set("limit", "100")
		if err := d.callAPI(endpoint, params, &page); err != nil {
			return nil, err
		}
		values = append(values, page.Values...)
		if page.IsLastPage || page.NextPageStart <= start {
			return values, nil
		}
		start = page.NextPageStart
	}
	return nil, fmt.Errorf("%s: more than %d pages", endpoint, maxBitbucketPages)
}

// callAPI performs a GET against the Bitbucket Data Center REST API, endpoint below rest/ (e.g. api/1.0/projects),
// and decodes the JSON result.
func (d *BitbucketDataCenterDownloader) callAPI(endpoint string, query url.Values, result any) error {
	u := d.baseURL.JoinPath("rest", endpoint)
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}

	var resp *http.Response
	for attempt := 0; ; attempt++ {
		if err := d.wait(); err != nil { // a retry takes a token too
			return err
		}
		req, err := http.NewRequestWithContext(d.ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		if d.token != "" {
			req.Header.Set("Authorization", "Bearer "+d.token)
		}
		req.Header.Set("Accept", "application/json")

		if resp, err = d.client.Do(req); err != nil {
			return err
		}
		if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
			d.lastDate = date
			if d.firstDate.IsZero() {
				d.firstDate = date
			}
		}
		if (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) || attempt == bitbucketMaxRetries {
			break
		}
		// Bitbucket's rate limit, or a server that is starting or busy: wait as it asks
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // so the connection can be reused
		resp.Body.Close()
		timer := time.NewTimer(bitbucketRetryWait(resp.Header.Get("Retry-After"), attempt))
		select {
		case <-d.ctx.Done():
			timer.Stop()
			return d.ctx.Err()
		case <-timer.C:
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return errBitbucketNotFound
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("GET %s: %w (status %d)", endpoint, errBitbucketDenied, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: unexpected status %d", endpoint, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

const (
	bitbucketMaxRetries   = 8               // a request answered 429 or 503 is sent again at most this often
	bitbucketMaxRetryWait = 5 * time.Minute // the longest wait between two tries
)

// bitbucketRetryBase is the first wait of the exponential backoff when an answer has no usable Retry-After.
var bitbucketRetryBase = time.Second

// bitbucketRetryWait returns how long to wait before trying a request again: its Retry-After (seconds or a date),
// else a backoff doubling from bitbucketRetryBase, never more than bitbucketMaxRetryWait.
func bitbucketRetryWait(retryAfter string, attempt int) time.Duration {
	wait := bitbucketRetryBase << min(attempt, 20)
	if secs, err := strconv.ParseInt(strings.TrimSpace(retryAfter), 10, 64); errors.Is(err, strconv.ErrRange) && secs > 0 {
		wait = bitbucketMaxRetryWait // more digits than an int64 holds
	} else if err == nil && secs >= 0 {
		wait = time.Duration(min(secs, int64(bitbucketMaxRetryWait/time.Second))) * time.Second
	} else if at, err := http.ParseTime(retryAfter); err == nil {
		wait = max(time.Until(at), 0)
	}
	return min(wait, bitbucketMaxRetryWait)
}

// archiveRepository archives a repository of the server (read-only, Bitbucket 8.0 and later): the only write the
// importer makes in Bitbucket. On an answer other than success it returns the status and Bitbucket's message.
func (d *BitbucketDataCenterDownloader) archiveRepository(key, slug string) (int, string, error) {
	u := d.baseURL.JoinPath("rest", "api", "1.0", "projects", key, "repos", slug)
	if err := d.wait(); err != nil {
		return 0, "", err
	}
	req, err := http.NewRequestWithContext(d.ctx, http.MethodPut, u.String(), strings.NewReader(`{"archived":true}`))
	if err != nil {
		return 0, "", err
	}
	if d.token != "" {
		req.Header.Set("Authorization", "Bearer "+d.token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 {
		return 0, "", nil
	}
	var answer struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&answer)
	msg := ""
	if len(answer.Errors) > 0 {
		msg = util.TruncateRunes(util.StripControl(answer.Errors[0].Message), 300)
	}
	return resp.StatusCode, msg, nil
}

// GetRepoInfo returns repository information.
// https://docs.atlassian.com/bitbucket-server/rest/latest/bitbucket-rest.html
func (d *BitbucketDataCenterDownloader) GetRepoInfo() (*base.Repository, error) {
	var repo struct {
		Slug        string `json:"slug"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Public      bool   `json:"public"`
		Links       struct {
			bitbucketCloneLinks
			Self []struct {
				Href string `json:"href"`
			} `json:"self"`
		} `json:"links"`
	}
	if err := d.callAPI(fmt.Sprintf("api/1.0/projects/%s/repos/%s", d.project, d.repoSlug), nil, &repo); err != nil {
		return nil, err
	}

	// The clone and browse URLs are built from the server the migration was started with, never taken from the API.
	if repo.Links.httpURL() == "" {
		return nil, fmt.Errorf("no HTTP clone link for %s/%s: HTTP(S) SCM hosting is probably disabled on the Bitbucket instance", d.project, d.repoSlug)
	}
	cloneURL := d.cloneURL(d.project, d.repoSlug)
	originalURL := d.baseURL.JoinPath("projects", strings.ToUpper(d.project), "repos", d.repoSlug, "browse").String()

	// Default branch is absent (404) for empty repositories; warn on any other failure.
	var defaultBranch struct {
		DisplayID string `json:"displayId"`
	}
	if err := d.callAPI(fmt.Sprintf("api/1.0/projects/%s/repos/%s/branches/default", d.project, d.repoSlug), nil, &defaultBranch); err != nil && !errors.Is(err, errBitbucketNotFound) {
		log.Warn("Unable to get the default branch of %s/%s: %v", d.project, d.repoSlug, err)
	}

	name := repo.Slug
	if name == "" {
		name = d.repoSlug
	}

	return &base.Repository{
		Name:          name,
		Owner:         d.project,
		Description:   repo.Description,
		IsPrivate:     !repo.Public,
		CloneURL:      cloneURL,
		OriginalURL:   originalURL,
		DefaultBranch: defaultBranch.DisplayID,
	}, nil
}

// bitbucketPullRequest is a pull request as the REST API lists it.
type bitbucketPullRequest struct {
	ID          int64        `json:"id"`
	Title       string       `json:"title"`
	Description string       `json:"description"`
	State       string       `json:"state"` // OPEN, MERGED, DECLINED
	Draft       bool         `json:"draft"`
	Locked      bool         `json:"locked"`
	CreatedDate int64        `json:"createdDate"`
	UpdatedDate int64        `json:"updatedDate"`
	ClosedDate  int64        `json:"closedDate"`
	FromRef     bitbucketRef `json:"fromRef"`
	ToRef       bitbucketRef `json:"toRef"`
	Author      struct {
		User bitbucketUser `json:"user"`
	} `json:"author"`
	Reviewers  []bitbucketReviewer `json:"reviewers"`
	Properties struct {
		MergeCommit struct {
			ID string `json:"id"`
		} `json:"mergeCommit"`
	} `json:"properties"`
}

// GetPullRequests returns pull requests of the repository, all states included.
// https://docs.atlassian.com/bitbucket-server/rest/latest/bitbucket-rest.html#idp304
func (d *BitbucketDataCenterDownloader) GetPullRequests(page, perPage int) ([]*base.PullRequest, bool, error) {
	var resp struct {
		IsLastPage    bool                   `json:"isLastPage"`
		NextPageStart int                    `json:"nextPageStart"`
		Values        []bitbucketPullRequest `json:"values"`
	}

	start := 0
	if page > 1 {
		start = max(0, d.prNextPageStart-d.prOverlap)
	}
	resume := bitbucketResumeFrom(d.ctx)
	if resume != nil && resume.err != nil {
		return nil, false, resume.err // the cursor of the previous page wasn't stored
	}
	query := url.Values{
		"state": {"ALL"},
		"order": {"OLDEST"}, // ascending IDs, so a resumed import continues after the last one it completed
		"start": {strconv.Itoa(start)},
		"limit": {strconv.Itoa(perPage)},
	}
	if err := d.callAPI(fmt.Sprintf("api/1.0/projects/%s/repos/%s/pull-requests", d.project, d.repoSlug), query, &resp); err != nil {
		return nil, false, err
	}
	if resume != nil && resume.listed == 0 { // the first page of this run
		resume.listed = bitbucketListedSince(d.lastDate)
	}

	if !resp.IsLastPage && resp.NextPageStart <= d.prNextPageStart {
		return nil, false, fmt.Errorf("pull requests: the next page starts at %d, not after %d", resp.NextPageStart, d.prNextPageStart)
	}

	prs := make([]*base.PullRequest, 0, len(resp.Values))
	var notes []bitbucketPRNote
	seen := d.prListed // read by an earlier page of this run
	if resume != nil {
		seen = max(seen, resume.cursor.PullRequest) // imported, with its comments and reviews, by an earlier run
	}
	last := seen
	var prev int64
	for _, pr := range resp.Values {
		if pr.ID <= prev {
			return nil, false, fmt.Errorf("pull request %d listed after %d: the server doesn't list them in ascending order", pr.ID, prev)
		}
		prev = pr.ID
		if pr.ID <= seen {
			continue
		}
		last = pr.ID
		result, err := d.convertPullRequest(pr)
		if err != nil {
			return nil, false, err
		}
		if outdated := result.Context.(*bitbucketPRContext).outdated; outdated > 0 {
			notes = append(notes, bitbucketPRNote{Number: pr.ID, Outdated: outdated})
		}
		prs = append(prs, result)
	}
	// only after the whole page, so a retried page starts where it did and adds no note twice
	d.prNextPageStart = resp.NextPageStart
	d.prOverlap = len(resp.Values) / 2
	d.prListed = last
	if resume != nil {
		resume.last = last
	}
	if n := bitbucketNotesFrom(d.ctx); n != nil {
		for _, note := range notes {
			n.add(note)
		}
	}

	return prs, resp.IsLastPage, nil
}

// convertPullRequest returns the pull request with its comments and reviews, read from its activities, as context.
func (d *BitbucketDataCenterDownloader) convertPullRequest(pr bitbucketPullRequest) (*base.PullRequest, error) {
	state := "open"
	merged := pr.State == "MERGED"
	var closed, mergedTime *time.Time
	if pr.State != "OPEN" {
		state = "closed"
		// fall back to the last update.
		closedAt := time.UnixMilli(pr.UpdatedDate)
		if pr.ClosedDate > 0 {
			closedAt = time.UnixMilli(pr.ClosedDate)
		}
		closed = &closedAt
		if merged {
			mergedTime = &closedAt
		}
	}

	head := base.PullRequestBranch{
		Ref:       pr.FromRef.DisplayID,
		SHA:       pr.FromRef.LatestCommit,
		RepoName:  pr.FromRef.Repository.Slug,
		OwnerName: pr.FromRef.Repository.Project.Key,
	}
	// A fork pull request's head is not fetched from the fork: Bitbucket keeps it in the target repository as
	// refs/pull-requests/<id>/from, which the mirror clone fetched, so the head commit is there even when the fork
	// isn't imported, is gone or can't be read, and no branch of the fork is added to the repository.

	result := &base.PullRequest{
		Number:         pr.ID,
		Title:          pr.Title,
		Content:        pr.Description,
		State:          state,
		IsDraft:        pr.Draft,
		IsLocked:       pr.Locked,
		PosterID:       pr.Author.User.ID,
		PosterName:     pr.Author.User.Name,
		PosterEmail:    pr.Author.User.EmailAddress,
		Created:        time.UnixMilli(pr.CreatedDate),
		Updated:        time.UnixMilli(pr.UpdatedDate),
		Closed:         closed,
		Merged:         merged,
		MergedTime:     mergedTime,
		MergeCommitSHA: pr.Properties.MergeCommit.ID,
		Head:           head,
		Base: base.PullRequestBranch{
			Ref:       pr.ToRef.DisplayID,
			SHA:       pr.ToRef.LatestCommit,
			RepoName:  pr.ToRef.Repository.Slug,
			OwnerName: pr.ToRef.Repository.Project.Key,
		},
		ForeignIndex: pr.ID,
	}

	// SECURITY: Ensure that the PR is safe
	_ = CheckAndEnsureSafePR(result, d.baseURL.String(), d)

	prCtx, err := d.fetchPullRequestActivities(pr.ID)
	if err != nil {
		return nil, err
	}
	prCtx.reconcileReviewers(pr.ID, pr.Reviewers, pr.State == "OPEN", time.UnixMilli(pr.UpdatedDate))
	prCtx.pr = pr
	result.Context = prCtx
	return result, nil
}

// bitbucketPRContext carries the comments and reviews of a pull request, collected once
// from its activity stream and served by GetComments/GetReviews.
type bitbucketPRContext struct {
	pr       bitbucketPullRequest // as listed
	comments []*base.Comment
	reviews  []*base.Review
	outdated int // inline comments Bitbucket marks outdated (orphaned)
}

// bitbucketReviewer is a reviewer of a pull request with their current status: APPROVED, NEEDS_WORK or UNAPPROVED.
type bitbucketReviewer struct {
	User               bitbucketUser `json:"user"`
	Status             string        `json:"status"`
	LastReviewedCommit string        `json:"lastReviewedCommit"`
}

// reconcileReviewers makes the reviews match the reviewers' current status, which the activity stream doesn't
// always show (a reviewer added without acting, an approval reset by a push): an unapproved reviewer keeps no
// approval or change request and, on an open pull request, gets a review request; an approving or "needs work"
// reviewer whose latest review says otherwise gets one in that state, dated at the pull request's last update.
func (p *bitbucketPRContext) reconcileReviewers(prID int64, reviewers []bitbucketReviewer, open bool, updated time.Time) {
	for _, r := range reviewers {
		state := ""
		switch r.Status {
		case "APPROVED":
			state = base.ReviewStateApproved
		case "NEEDS_WORK":
			state = base.ReviewStateChangesRequested
		}
		isVerdict := func(review *base.Review) bool {
			return review.ReviewerID == r.User.ID && (review.State == base.ReviewStateApproved || review.State == base.ReviewStateChangesRequested)
		}
		latest := -1
		for i, review := range p.reviews {
			if isVerdict(review) {
				latest = i
			}
		}
		switch {
		case state == "":
			// unapproved: no earlier approval or request for changes may survive
			p.reviews = slices.DeleteFunc(p.reviews, isVerdict)
		case latest < 0 || p.reviews[latest].State != state:
			p.reviews = append(p.reviews, &base.Review{
				IssueIndex: prID, ReviewerID: r.User.ID, ReviewerName: r.User.Name, State: state, CreatedAt: updated,
			})
		}
		// the latest approval or request for changes keeps the commit the reviewer last reviewed
		for _, review := range slices.Backward(p.reviews) {
			if isVerdict(review) {
				review.CommitID = r.LastReviewedCommit
				break
			}
		}
		if state == "" && open {
			p.reviews = append(p.reviews, &base.Review{
				IssueIndex: prID, ReviewerID: r.User.ID, ReviewerName: r.User.Name, State: base.ReviewStateRequestReview, CreatedAt: updated,
			})
		}
	}
}

type bitbucketComment struct {
	ID          int64              `json:"id"`
	Text        string             `json:"text"`
	Author      bitbucketUser      `json:"author"`
	CreatedDate int64              `json:"createdDate"`
	UpdatedDate int64              `json:"updatedDate"`
	Severity    string             `json:"severity"` // BLOCKER for a task
	State       string             `json:"state"`    // a task's OPEN or RESOLVED
	Comments    []bitbucketComment `json:"comments"`
}

// task returns the state of a comment that is a task, "" for any other comment.
func (c bitbucketComment) task() string {
	switch {
	case c.Severity != "BLOCKER":
		return ""
	case c.State == "RESOLVED":
		return base.TaskDone
	default:
		return base.TaskOpen
	}
}

// addCommentThread flattens a comment and its replies into plain comments; replies carry
// their parent id in Meta["ReplyTo"] so the uploader links them to the parent.
func (p *bitbucketPRContext) addCommentThread(prID int64, c bitbucketComment, replyTo int64, seen map[int64]bool) {
	if !seen[c.ID] {
		seen[c.ID] = true
		comment := &base.Comment{
			IssueIndex:  prID,
			Index:       c.ID,
			PosterID:    c.Author.ID,
			PosterName:  c.Author.Name,
			PosterEmail: c.Author.EmailAddress,
			Created:     time.UnixMilli(c.CreatedDate),
			Updated:     time.UnixMilli(c.UpdatedDate),
			Content:     c.Text,
			Task:        c.task(),
		}
		if replyTo != 0 {
			comment.Meta = map[string]any{"ReplyTo": replyTo}
		}
		p.comments = append(p.comments, comment)
	}
	for _, child := range c.Comments {
		p.addCommentThread(prID, child, c.ID, seen)
	}
}

// addInlineThread converts an inline (diff-anchored) comment thread into a single review;
// every comment carries its own author so replies keep their attribution.
func (p *bitbucketPRContext) addInlineThread(prID int64, c bitbucketComment, treePath string, line, extraLines int64, commitID string, outdated bool, seen map[int64]bool) {
	// The uploader drops code comments without a diff hunk and rebuilds the displayed patch
	// from git; Bitbucket anchors carry no hunk text, so provide a minimal valid header.
	hunkLine := max(line, -line, 1)
	diffHunk := fmt.Sprintf("@@ -%d +%d @@", hunkLine, hunkLine)

	review := &base.Review{
		ID:           c.ID,
		IssueIndex:   prID,
		ReviewerID:   c.Author.ID,
		ReviewerName: c.Author.Name,
		State:        base.ReviewStateCommented,
		CreatedAt:    time.UnixMilli(c.CreatedDate),
	}

	var collect func(bitbucketComment)
	collect = func(cc bitbucketComment) {
		if !seen[cc.ID] {
			seen[cc.ID] = true
			review.Comments = append(review.Comments, &base.ReviewComment{
				ID:              cc.ID,
				Content:         cc.Text,
				TreePath:        treePath,
				Line:            int(line),
				ExtraLinesCount: extraLines,
				CommitID:        commitID,
				DiffHunk:        diffHunk,
				Invalidated:     outdated,
				PosterID:        cc.Author.ID,
				PosterName:      cc.Author.Name,
				CreatedAt:       time.UnixMilli(cc.CreatedDate),
				UpdatedAt:       time.UnixMilli(cc.UpdatedDate),
				Task:            cc.task(),
			})
		}
		for _, child := range cc.Comments {
			collect(child)
		}
	}
	collect(c)

	if len(review.Comments) > 0 {
		p.reviews = append(p.reviews, review)
		if outdated {
			p.outdated++
		}
	}
}

// bitbucketEventTypes are the pull request activities imported as timeline entries.
var bitbucketEventTypes = map[string]issues_model.CommentType{
	"MERGED":   issues_model.CommentTypeMergePull,
	"DECLINED": issues_model.CommentTypeClose,
	"REOPENED": issues_model.CommentTypeReopen,
}

type bitbucketActivity struct {
	ID            int64             `json:"id"`
	Action        string            `json:"action"`
	CommentAction string            `json:"commentAction"`
	CreatedDate   int64             `json:"createdDate"`
	User          bitbucketUser     `json:"user"`
	Comment       *bitbucketComment `json:"comment"`
	CommentAnchor *struct {
		Path     string `json:"path"`
		Line     int64  `json:"line"`
		FileType string `json:"fileType"` // FROM (old file) or TO (new file)
		ToHash   string `json:"toHash"`
		Orphaned bool   `json:"orphaned"` // outdated: the anchored line is no longer in the diff
		// Present when the comment spans a line range (Bitbucket 9.2+); Line is then the last line.
		MultilineMarker *struct {
			StartLine int64 `json:"startLine"`
		} `json:"multilineMarker"`
	} `json:"commentAnchor"`
}

// fetchPullRequestActivities collects comments, inline comments and reviews from the
// activity stream of a pull request.
// https://docs.atlassian.com/bitbucket-server/rest/latest/bitbucket-rest.html
func (d *BitbucketDataCenterDownloader) fetchPullRequestActivities(prID int64) (*bitbucketPRContext, error) {
	var activities []bitbucketActivity
	start := 0
	for {
		var resp struct {
			IsLastPage    bool                `json:"isLastPage"`
			NextPageStart int                 `json:"nextPageStart"`
			Values        []bitbucketActivity `json:"values"`
		}
		query := url.Values{
			"start": {strconv.Itoa(start)},
			"limit": {"100"},
		}
		if err := d.callAPI(fmt.Sprintf("api/1.0/projects/%s/repos/%s/pull-requests/%d/activities", d.project, d.repoSlug, prID), query, &resp); err != nil {
			return nil, err
		}
		activities = append(activities, resp.Values...)
		if resp.IsLastPage {
			break
		}
		start = resp.NextPageStart
	}

	prCtx := &bitbucketPRContext{}
	// A comment can surface both as its own activity and nested in the snapshot of its
	// thread's activity: keep each comment once.
	seen := make(map[int64]bool)

	// Activities are returned newest first; process oldest first so a thread is grouped on
	// its opening activity and comments stay chronological.
	for _, act := range slices.Backward(activities) {
		switch act.Action {
		case "APPROVED":
			prCtx.reviews = append(prCtx.reviews, &base.Review{
				ID:           act.ID,
				IssueIndex:   prID,
				ReviewerID:   act.User.ID,
				ReviewerName: act.User.Name,
				State:        base.ReviewStateApproved,
				CreatedAt:    time.UnixMilli(act.CreatedDate),
			})
		case "REVIEWED": // the reviewer marked the pull request as "needs work"
			prCtx.reviews = append(prCtx.reviews, &base.Review{
				ID:           act.ID,
				IssueIndex:   prID,
				ReviewerID:   act.User.ID,
				ReviewerName: act.User.Name,
				State:        base.ReviewStateChangesRequested,
				CreatedAt:    time.UnixMilli(act.CreatedDate),
			})
		case "UNAPPROVED": // the reviewer withdrew an earlier approval or "needs work": drop it
			for i, r := range slices.Backward(prCtx.reviews) {
				if r.ReviewerID == act.User.ID && (r.State == base.ReviewStateApproved || r.State == base.ReviewStateChangesRequested) {
					prCtx.reviews = slices.Delete(prCtx.reviews, i, i+1)
					break
				}
			}
		case "MERGED", "DECLINED", "REOPENED":
			// a timeline entry; keyed by the negative activity ID, so it never meets a comment ID
			prCtx.comments = append(prCtx.comments, &base.Comment{
				IssueIndex:  prID,
				Index:       -act.ID,
				CommentType: bitbucketEventTypes[act.Action].String(),
				PosterID:    act.User.ID,
				PosterName:  act.User.Name,
				PosterEmail: act.User.EmailAddress,
				Created:     time.UnixMilli(act.CreatedDate),
			})
		case "COMMENTED":
			if act.Comment == nil || act.CommentAction != "ADDED" {
				continue
			}
			if act.CommentAnchor != nil {
				line := act.CommentAnchor.Line
				extraLines := int64(0)
				// Bitbucket anchors a range on its last line, Forgejo on its first.
				if m := act.CommentAnchor.MultilineMarker; m != nil && m.StartLine > 0 && m.StartLine <= line {
					extraLines = line - m.StartLine
					line = m.StartLine
				}
				// Negative line means the old (left) side of the diff.
				if act.CommentAnchor.FileType == "FROM" {
					line = -line
				}
				prCtx.addInlineThread(prID, *act.Comment, act.CommentAnchor.Path, line, extraLines, act.CommentAnchor.ToHash, act.CommentAnchor.Orphaned, seen)
			} else {
				prCtx.addCommentThread(prID, *act.Comment, 0, seen)
			}
		}
	}

	return prCtx, nil
}

// GetComments returns the comments of a pull request, collected with its activities.
func (d *BitbucketDataCenterDownloader) GetComments(commentable base.Commentable) ([]*base.Comment, bool, error) {
	prCtx, ok := commentable.GetContext().(*bitbucketPRContext)
	if !ok {
		return nil, false, fmt.Errorf("unexpected context: %+v", commentable.GetContext())
	}
	return prCtx.comments, true, nil
}

// SupportCommentReplyTo return true: replies carry their parent id in Meta["ReplyTo"].
func (d *BitbucketDataCenterDownloader) SupportCommentReplyTo() bool {
	return true
}

// GetReviews returns the reviews (approvals, change requests and inline comments) of a
// pull request, collected with its activities.
func (d *BitbucketDataCenterDownloader) GetReviews(reviewable base.Reviewable) ([]*base.Review, error) {
	commentable, ok := reviewable.(base.Commentable)
	if !ok {
		return nil, fmt.Errorf("unexpected reviewable: %+v", reviewable)
	}
	prCtx, ok := commentable.GetContext().(*bitbucketPRContext)
	if !ok {
		return nil, fmt.Errorf("unexpected context: %+v", commentable.GetContext())
	}
	return prCtx.reviews, nil
}
