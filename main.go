// main.go
// Usage:
//   export GITHUB_TOKEN=xxxxx
//   go run . \
//     -repos repos.txt \
//     -out prs.csv \
//     -since 2020-01-01 \
//     -until 2025-12-31
//
// repos.txt format (one per line):
//   owner/repo
//
// Notes:
// - Uses GitHub GraphQL search which returns max 1,000 results per query,
//   so this program splits time ranges until each range has <= threshold results.  :contentReference[oaicite:2]{index=2}
// - Observes secondary rate limits by checking rateLimit and sleeping when low. :contentReference[oaicite:3]{index=3}

package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const githubGraphQLEndpoint = "https://api.github.com/graphql"

type Config struct {
	Token             string
	ReposPath         string
	OutCSV            string
	DiscordWebhookURL string
	Since             time.Time
	Until             time.Time
	CountThreshold    int // split until search.issueCount <= this
	MaxConcurrent     int // not used in this sequential version (kept for extension)
	MinRangeDaysSplit int // if range <= this, don't split further (safety)
}

type PRRow struct {
	RepoName     string
	PRID         string
	PRNumber     int
	AuthorLogin  string
	OpenedAt     string
	ClosedAt     string
	Merged       bool
	MergedAt     string
	Additions    int
	Deletions    int
	ChangedFiles int
	Commits      int
}

type graphQLRequest struct {
	Query     string                 `json:"query"`
	Variables map[string]interface{} `json:"variables,omitempty"`
}

type graphQLError struct {
	Message string `json:"message"`
}

type graphQLResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []graphQLError  `json:"errors"`
}

// --- Search response structs ---
type searchResp struct {
	Search struct {
		IssueCount int `json:"issueCount"`
		PageInfo   struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
		Nodes []struct {
			Typename     string `json:"__typename"`
			ID           string `json:"id"`
			Number       int    `json:"number"`
			CreatedAt    string `json:"createdAt"`
			ClosedAt     string `json:"closedAt"`
			MergedAt     string `json:"mergedAt"`
			Additions    int    `json:"additions"`
			Deletions    int    `json:"deletions"`
			ChangedFiles int    `json:"changedFiles"`
			Commits      struct {
				TotalCount int `json:"totalCount"`
			} `json:"commits"`
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
			Repository struct {
				NameWithOwner string `json:"nameWithOwner"`
			} `json:"repository"`
		} `json:"nodes"`
	} `json:"search"`
	RateLimit struct {
		Limit     int    `json:"limit"`
		Remaining int    `json:"remaining"`
		Used      int    `json:"used"`
		ResetAt   string `json:"resetAt"`
		Cost      int    `json:"cost"`
	} `json:"rateLimit"`
}

var searchQuery = `
query($q:String!, $after:String) {
  rateLimit {
    limit
    remaining
    used
    resetAt
    cost
  }
  search(query:$q, type:ISSUE, first:100, after:$after) {
    issueCount
    pageInfo { hasNextPage endCursor }
    nodes {
      __typename
      ... on PullRequest {
        id
        number
        createdAt
        closedAt
        mergedAt
        additions
        deletions
        changedFiles
        commits { totalCount }
        author { login }
        repository { nameWithOwner }
      }
    }
  }
}
`

// count only query (cheap)
var countOnlyQuery = `
query($q:String!) {
  rateLimit { limit remaining used resetAt cost }
  search(query:$q, type:ISSUE, first:1) {
    issueCount
  }
}
`

func main() {
	var cfg Config
	var sinceStr, untilStr string

	flag.StringVar(&cfg.ReposPath, "repos", "repositories.txt", "path to repos list (owner/repo per line)")
	flag.StringVar(&cfg.OutCSV, "out", "prs.csv", "output CSV path")
	flag.StringVar(&sinceStr, "since", "2020-01-01", "start date (YYYY-MM-DD), inclusive")
	flag.StringVar(&untilStr, "until", "2025-12-31", "end date (YYYY-MM-DD), inclusive")
	flag.IntVar(&cfg.CountThreshold, "threshold", 900, "split time ranges until PR count <= threshold (must be < 1000)")
	flag.IntVar(&cfg.MinRangeDaysSplit, "minRangeDays", 1, "do not split ranges shorter than this many days (safety)")
	flag.Parse()

	// Load .env file if it exists
	_ = godotenv.Load()

	cfg.Token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	if cfg.Token == "" {
		fatal("GITHUB_TOKEN is required (export GITHUB_TOKEN=...)")
	}

	cfg.DiscordWebhookURL = strings.TrimSpace(os.Getenv("DISCORD_WEBHOOK_URL"))

	if cfg.CountThreshold <= 0 || cfg.CountThreshold >= 1000 {
		fatal("threshold must be in [1, 999]")
	}

	var err error
	cfg.Since, err = parseDate(sinceStr)
	if err != nil {
		fatal("invalid -since: " + err.Error())
	}
	cfg.Until, err = parseDate(untilStr)
	if err != nil {
		fatal("invalid -until: " + err.Error())
	}
	if cfg.Until.Before(cfg.Since) {
		fatal("-until must be >= -since")
	}

	repos, err := readRepos(cfg.ReposPath)
	if err != nil {
		fatal("read repos: " + err.Error())
	}
	if len(repos) == 0 {
		fatal("no repos found in " + cfg.ReposPath)
	}

	client := &http.Client{Timeout: 60 * time.Second}

	// CSV writer
	outFile, err := os.Create(cfg.OutCSV)
	if err != nil {
		fatal("create out csv: " + err.Error())
	}
	defer outFile.Close()

	cw := csv.NewWriter(outFile)
	defer cw.Flush()

	header := []string{
		"repo_name", "pr_id", "pr_number", "author_login",
		"opened_at", "closed_at", "merged", "merged_at",
		"additions", "deletions", "changed_files", "commits",
	}
	if err := cw.Write(header); err != nil {
		fatal("write csv header: " + err.Error())
	}

	ctx := context.Background()
	totalRows := 0

	startTime := time.Now()

	for i, repo := range repos {
		// Progress notification
		duration := time.Since(startTime).Round(time.Second)
		msg := fmt.Sprintf("🚀 **Progress**: Mining `%s` (%d/%d)\n⏳ **Duration**: %s", repo, i+1, len(repos), duration)
		notifyDiscord(cfg.DiscordWebhookURL, msg)

		fmt.Fprintf(os.Stderr, "\n[%d/%d] == Repo: %s ==\n", i+1, len(repos), repo)

		ranges, err := splitRangesToThreshold(ctx, client, cfg, repo, cfg.Since, cfg.Until)
		if err != nil {
			logMsg := fmt.Sprintf("⚠️ **Error** splitting ranges for `%s`: %v", repo, err)
			notifyDiscord(cfg.DiscordWebhookURL, logMsg)
			fmt.Fprintf(os.Stderr, "  [FATAL] Split ranges failed: %v\n", err)
			continue
		}

		logMsg := fmt.Sprintf("📋 **Log**: `%s` split into %d time ranges", repo, len(ranges))
		notifyDiscord(cfg.DiscordWebhookURL, logMsg)
		fmt.Fprintf(os.Stderr, "  [INFO] Split into %d time ranges\n", len(ranges))

		for j, r := range ranges {
			fmt.Fprintf(os.Stderr, "  (%d/%d) Fetching %s..%s ... ", j+1, len(ranges), r.Start.Format("2006-01-02"), r.End.Format("2006-01-02"))

			rows, err := fetchAllPRsInRange(ctx, client, cfg, repo, r.Start, r.End)
			if err != nil {
				errMsg := fmt.Sprintf("❌ **Error** fetching `%s` (%s..%s): %v", repo, r.Start.Format("2006-01-02"), r.End.Format("2006-01-02"), err)
				notifyDiscord(cfg.DiscordWebhookURL, errMsg)
				fmt.Fprintf(os.Stderr, "\n  [ERROR] Failed to fetch: %v\n", err)
				continue
			}
			for _, pr := range rows {
				record := []string{
					pr.RepoName,
					pr.PRID,
					fmt.Sprintf("%d", pr.PRNumber),
					pr.AuthorLogin,
					pr.OpenedAt,
					pr.ClosedAt,
					fmt.Sprintf("%t", pr.Merged),
					pr.MergedAt,
					fmt.Sprintf("%d", pr.Additions),
					fmt.Sprintf("%d", pr.Deletions),
					fmt.Sprintf("%d", pr.ChangedFiles),
					fmt.Sprintf("%d", pr.Commits),
				}
				if err := cw.Write(record); err != nil {
					fatal("write csv row: " + err.Error())
				}
				totalRows++
			}
			cw.Flush()
			if err := cw.Error(); err != nil {
				fatal("csv flush: " + err.Error())
			}
			fmt.Fprintf(os.Stderr, "  wrote %d rows for %s..%s\n", len(rows), r.Start.Format("2006-01-02"), r.End.Format("2006-01-02"))
		}
	}

	finalMsg := fmt.Sprintf("✅ **Done**: Mining finished.\n📊 **Total Rows**: %d\n📁 **Output**: `%s`", totalRows, cfg.OutCSV)
	notifyDiscord(cfg.DiscordWebhookURL, finalMsg)

	fmt.Fprintf(os.Stderr, "DONE. total rows=%d out=%s\n", totalRows, cfg.OutCSV)
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, "ERROR:", msg)
	os.Exit(1)
}

func parseDate(s string) (time.Time, error) {
	// parse as UTC midnight
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func readRepos(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(b), "\n")
	var repos []string
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		// minimal validation: "owner/repo"
		if !strings.Contains(ln, "/") {
			return nil, fmt.Errorf("invalid repo line: %q (expected owner/repo)", ln)
		}
		repos = append(repos, ln)
	}
	return repos, nil
}

// --- Range splitting ---

type DateRange struct {
	Start time.Time // inclusive
	End   time.Time // inclusive
}

func splitRangesToThreshold(ctx context.Context, client *http.Client, cfg Config, repo string, start, end time.Time) ([]DateRange, error) {
	// Recursively split [start,end] until PR count <= threshold or range is too small to split.
	q := buildSearchQuery(repo, start, end)
	count, rl, err := searchCount(ctx, client, cfg.Token, q)
	if err != nil {
		return nil, err
	}
	maybeSleepForRateLimit(rl)

	days := int(end.Sub(start).Hours()/24) + 1
	if count <= cfg.CountThreshold || days <= cfg.MinRangeDaysSplit {
		return []DateRange{{Start: start, End: end}}, nil
	}

	// split by midpoint day
	mid := start.Add(time.Duration(days/2) * 24 * time.Hour)
	// ensure mid is within (start,end)
	if !mid.After(start) {
		mid = start.Add(24 * time.Hour)
	}
	if !mid.Before(end) {
		// cannot split further
		return []DateRange{{Start: start, End: end}}, nil
	}

	leftEnd := mid.Add(-24 * time.Hour)
	left, err := splitRangesToThreshold(ctx, client, cfg, repo, start, leftEnd)
	if err != nil {
		return nil, err
	}
	right, err := splitRangesToThreshold(ctx, client, cfg, repo, mid, end)
	if err != nil {
		return nil, err
	}
	return append(left, right...), nil
}

func buildSearchQuery(repo string, start, end time.Time) string {
	// GitHub search syntax example:
	// repo:owner/name is:pr is:public created:YYYY-MM-DD..YYYY-MM-DD
	// (The created range is inclusive on GitHub search.)
	// See GitHub search query language usage patterns. :contentReference[oaicite:4]{index=4}
	return fmt.Sprintf("repo:%s is:pr is:public created:%s..%s",
		repo,
		start.Format("2006-01-02"),
		end.Format("2006-01-02"),
	)
}

// --- Fetching ---

func fetchAllPRsInRange(ctx context.Context, client *http.Client, cfg Config, repo string, start, end time.Time) ([]PRRow, error) {
	q := buildSearchQuery(repo, start, end)
	var after *string
	var out []PRRow

	for {
		resp, rl, err := searchPRPage(ctx, client, cfg.Token, q, after)
		if err != nil {
			return nil, err
		}
		maybeSleepForRateLimit(rl)

		for _, n := range resp.Search.Nodes {
			if n.Typename != "PullRequest" {
				continue
			}
			author := ""
			if n.Author != nil {
				author = n.Author.Login
			}
			merged := n.MergedAt != ""

			out = append(out, PRRow{
				RepoName:     n.Repository.NameWithOwner,
				PRID:         n.ID,
				PRNumber:     n.Number,
				AuthorLogin:  author,
				OpenedAt:     n.CreatedAt,
				ClosedAt:     n.ClosedAt,
				Merged:       merged,
				MergedAt:     n.MergedAt,
				Additions:    n.Additions,
				Deletions:    n.Deletions,
				ChangedFiles: n.ChangedFiles,
				Commits:      n.Commits.TotalCount,
			})
		}

		if !resp.Search.PageInfo.HasNextPage {
			break
		}
		cur := resp.Search.PageInfo.EndCursor
		if cur == "" {
			break
		}
		after = &cur
	}

	return out, nil
}

func searchCount(ctx context.Context, client *http.Client, token, q string) (int, rateLimitInfo, error) {
	vars := map[string]interface{}{"q": q}
	raw, err := doGraphQLWithRetry(ctx, client, token, countOnlyQuery, vars)
	if err != nil {
		return 0, rateLimitInfo{}, err
	}
	var parsed searchResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0, rateLimitInfo{}, err
	}
	rl := rateLimitInfo{
		Limit:     parsed.RateLimit.Limit,
		Remaining: parsed.RateLimit.Remaining,
		Used:      parsed.RateLimit.Used,
		ResetAt:   parsed.RateLimit.ResetAt,
		Cost:      parsed.RateLimit.Cost,
	}
	return parsed.Search.IssueCount, rl, nil
}

func searchPRPage(ctx context.Context, client *http.Client, token, q string, after *string) (searchResp, rateLimitInfo, error) {
	vars := map[string]interface{}{
		"q": q,
	}
	if after != nil {
		vars["after"] = *after
	} else {
		vars["after"] = nil
	}

	raw, err := doGraphQLWithRetry(ctx, client, token, searchQuery, vars)
	if err != nil {
		return searchResp{}, rateLimitInfo{}, err
	}

	var parsed searchResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return searchResp{}, rateLimitInfo{}, err
	}

	rl := rateLimitInfo{
		Limit:     parsed.RateLimit.Limit,
		Remaining: parsed.RateLimit.Remaining,
		Used:      parsed.RateLimit.Used,
		ResetAt:   parsed.RateLimit.ResetAt,
		Cost:      parsed.RateLimit.Cost,
	}
	return parsed, rl, nil
}

// --- GraphQL HTTP ---

// 指数バックオフによるリトライを伴うGraphQL実行
func doGraphQLWithRetry(ctx context.Context, client *http.Client, token, query string, variables map[string]interface{}) ([]byte, error) {
	maxRetries := 5
	baseWait := 2 * time.Second

	for i := 0; i < maxRetries; i++ {
		data, err := doGraphQL(ctx, client, token, query, variables)
		if err == nil {
			return data, nil
		}

		// リトライすべきエラーか判定
		if isRetriable(err) {
			wait := baseWait * (1 << i) // 2s, 4s, 8s, 16s...
			fmt.Fprintf(os.Stderr, "  [RETRY] Attempt %d/%d failed: %v. Retrying in %v...\n", i+1, maxRetries, err, wait)

			select {
			case <-time.After(wait):
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		// リトライ不可（401, 403, クエリミス等）は即座に返却
		return nil, err
	}
	return nil, fmt.Errorf("max retries reached")
}

// リトライすべきエラー（502, 504, JSONデコード不全, 二次レート制限）を判定
func isRetriable(err error) bool {
	msg := err.Error()
	// 502, 504, タイムアウト, JSONエラー, GitHubの二次制限メッセージをチェック
	return strings.Contains(msg, "502") ||
		strings.Contains(msg, "504") ||
		strings.Contains(msg, "unexpected end of JSON") ||
		strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "secondary rate limit")
}

func doGraphQL(ctx context.Context, client *http.Client, token, query string, variables map[string]interface{}) ([]byte, error) {
	reqBody, err := json.Marshal(graphQLRequest{
		Query:     query,
		Variables: variables,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, githubGraphQLEndpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	body, _ := io.ReadAll(res.Body)

	if res.StatusCode == 401 || res.StatusCode == 403 {
		return nil, fmt.Errorf("github graphql auth/permission error: status=%d body=%s", res.StatusCode, truncate(body, 600))
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("github graphql http error: status=%d body=%s", res.StatusCode, truncate(body, 600))
	}

	var gr graphQLResponse
	if err := json.Unmarshal(body, &gr); err != nil {
		return nil, fmt.Errorf("decode graphql response: %w body=%s", err, truncate(body, 600))
	}
	if len(gr.Errors) > 0 {
		// typical errors include rate limit secondary throttling
		msgs := make([]string, 0, len(gr.Errors))
		for _, e := range gr.Errors {
			msgs = append(msgs, e.Message)
		}
		return nil, errors.New("graphql errors: " + strings.Join(msgs, " | "))
	}
	if len(gr.Data) == 0 {
		return nil, errors.New("graphql: empty data")
	}
	return gr.Data, nil
}

func truncate(b []byte, n int) string {
	s := string(b)
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// --- Rate limiting helper ---

type rateLimitInfo struct {
	Limit     int
	Remaining int
	Used      int
	ResetAt   string
	Cost      int
}

func maybeSleepForRateLimit(rl rateLimitInfo) {
	// This is a conservative throttle to avoid secondary rate limiting. :contentReference[oaicite:5]{index=5}
	// If Remaining is low, sleep until reset time (plus small buffer).
	if rl.Remaining <= 50 && rl.ResetAt != "" {
		resetAt, err := time.Parse(time.RFC3339, rl.ResetAt)
		if err == nil {
			d := time.Until(resetAt.Add(3 * time.Second))
			if d > 0 && d < 10*time.Minute {
				time.Sleep(d)
				return
			}
		}
	}
	// Light delay to avoid bursts (helps with secondary throttles).
	time.Sleep(120 * time.Millisecond)
}

// --- Discord Notification ---

func notifyDiscord(webhookURL, msg string) {
	if webhookURL == "" {
		return
	}

	// Create JSON payload
	payload := map[string]string{"content": msg}
	jsonBody, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  [WARN] Failed to marshal Discord payload: %v\n", err)
		return
	}

	// Send POST request
	resp, err := http.Post(webhookURL, "application/json", bytes.NewBuffer(jsonBody))
	if err != nil {
		fmt.Fprintf(os.Stderr, "  [WARN] Failed to send Discord notification: %v\n", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "  [WARN] Discord API returned status: %d\n", resp.StatusCode)
	}
}
