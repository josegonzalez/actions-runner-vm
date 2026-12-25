package gitea

import (
	"cmp"
	"context"
	"encoding/json"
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
	"unicode/utf8"
)

const (
	// pageSize is lowered by the server if its own limit is smaller
	pageSize = 100
	// defaultPageSize is the server's own limit, unless it is configured
	defaultPageSize = 50
	// maxLabelsSize is far above the labels of any pool. Without it, the users
	// of one repository could fill arvm's memory.
	maxLabelsSize = 1 << 10
	// The longest texts that are kept, in characters
	maxNameLength       = 255
	maxRepositoryLength = 512

	// The limits of one listing. The first pass may use half of each, so that
	// there is something left to read the newest jobs first.
	listTimeout     = time.Minute
	maxListPasses   = 5
	maxListRequests = 1000
	maxListJobs     = 20000
)

var (
	// errListLimit means that a listing reached one of its limits
	errListLimit = errors.New("the list is too long")
	// errTextTooLong means that a job has a text that is too long to keep
	errTextTooLong = errors.New("a text of the job is too long")
)

// Job is a workflow job. A re-run creates jobs with new IDs.
type Job struct {
	ID    int64  `json:"id"`
	RunID int64  `json:"run_id"`
	Name  string `json:"name"`
	// Labels is empty if LabelsTooLong is set, which no pool can match
	Labels        []string `json:"labels"`
	LabelsTooLong bool     `json:"-"`
	Status        string   `json:"status"`
	Conclusion    string   `json:"conclusion"`
	// RunnerID is 0 until a runner has the job, and stays set when it is done
	RunnerID int64 `json:"runner_id"`
	// RunnerName is empty once an ephemeral runner has finished the job
	RunnerName string `json:"runner_name"`
	// The times are zero until they are known
	CreatedAt   time.Time `json:"created_at"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	// Repository is the owner and name of the job's repository
	Repository string `json:"-"`
}

// JobList is the result of ListJobs.
type JobList struct {
	// Jobs is sorted by ID
	Jobs []Job
	// Skipped has an error for each job that is too large or has a text that is
	// too long. A runner without a job in Jobs may have it.
	Skipped []error
	// Incomplete is set, with the reason, if jobs may be missing because there
	// are too many, they changed too often or reading them took too long. The
	// list can still be used for demand, but not to decide that a runner has no
	// job.
	Incomplete error
}

// jobAnswer is a job as Gitea sends it.
type jobAnswer struct {
	Job
	Labels json.RawMessage `json:"labels"`
	URL    string          `json:"url"`
}

// job checks and converts a job. It does not keep anything of unlimited size.
func (a jobAnswer) job() (Job, error) {
	job := a.Job
	if job.ID <= 0 {
		return Job{}, errInvalidResponse
	}
	if len(a.Labels) > maxLabelsSize {
		job.LabelsTooLong = true
	} else if len(a.Labels) > 0 && json.Unmarshal(a.Labels, &job.Labels) != nil {
		return Job{}, errInvalidResponse
	}
	if name := []rune(job.Name); len(name) > maxNameLength {
		job.Name = string(name[:maxNameLength])
	}
	// Gitea reports times that it does not know yet as 1970
	for _, t := range []*time.Time{&job.CreatedAt, &job.StartedAt, &job.CompletedAt} {
		if t.Unix() == 0 {
			*t = time.Time{}
		}
	}

	for _, text := range []string{job.Status, job.Conclusion, job.RunnerName} {
		if utf8.RuneCountInString(text) > maxNameLength {
			return Job{}, errTextTooLong
		}
	}
	// Only the path counts, since Gitea may know itself by another address. It
	// ends in /repos/{owner}/{name}/actions/jobs/{id}.
	if u, err := url.Parse(a.URL); err == nil {
		parts := strings.Split(u.Path, "/")
		if n := len(parts); n >= 6 && parts[n-6] == "repos" && parts[n-3] == "actions" && parts[n-2] == "jobs" {
			repository := parts[n-5] + "/" + parts[n-4]
			if utf8.RuneCountInString(repository) > maxRepositoryLength {
				return Job{}, errTextTooLong
			}
			if _, err := repositoryPath(repository); err == nil {
				job.Repository = repository
				return job, nil
			}
		}
	}
	return Job{}, fmt.Errorf("job %d has no usable url", job.ID)
}

// GetJob returns a job of a repository, given as owner/name. The error is
// ErrNotFound if the repository does not have the job, and
// ErrRepositoryNotFound if the token cannot see the repository.
func (c *Client) GetJob(ctx context.Context, repository string, id int64) (*Job, error) {
	job, err := c.getJob(ctx, repository, id)
	if err != nil {
		return nil, fmt.Errorf("failed to get Gitea job %d: %w", id, err)
	}
	return job, nil
}

func (c *Client) getJob(ctx context.Context, repository string, id int64) (*Job, error) {
	path, err := repositoryPath(repository)
	if err != nil {
		return nil, err
	}
	path += "/actions/jobs"
	var answer jobAnswer
	err = c.api(ctx, http.MethodGet, path+"/"+strconv.FormatInt(id, 10), http.StatusOK, decodeInto(&answer, c.maxJobsSize))
	if isMissing(err) {
		err = c.confirmGone(ctx, path, "jobs")
		if isMissing(err) {
			err = ErrRepositoryNotFound
		}
	}
	if err != nil {
		return nil, err
	}
	job, err := answer.job()
	if err != nil {
		return nil, err
	}
	if job.ID != id {
		return nil, errInvalidResponse
	}
	return &job, nil
}

// ListJobs returns the jobs of the scope that have the given status.
//
// Gitea lists jobs in pages, and a job moves to another page when one before it
// changes its status. A list of more than one page is therefore read until a
// pass finds no job that the earlier ones missed. This makes it unlikely that
// a job is missing, but not impossible, so callers must not delete anything
// because of a single list, and not at all because of one that is Incomplete or
// has Skipped jobs. Jobs can also be in the list although their status has
// changed since.
func (c *Client) ListJobs(ctx context.Context, status string) (*JobList, error) {
	l := listing{client: c, status: status, jobs: map[int64]Job{}, skipped: map[int64]error{}}
	incomplete, err := l.read(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list %s Gitea jobs: %w", status, err)
	}
	jobs := slices.SortedFunc(maps.Values(l.jobs), func(a, b Job) int { return cmp.Compare(a.ID, b.ID) })
	var skipped []error
	for _, id := range slices.Sorted(maps.Keys(l.skipped)) {
		skipped = append(skipped, l.skipped[id])
	}
	for range l.tooLarge {
		skipped = append(skipped, fmt.Errorf("skipped one of the %s Gitea jobs: %w", status, errTooLarge))
	}
	return &JobList{Jobs: jobs, Skipped: skipped, Incomplete: incomplete}, nil
}

// listing collects the jobs of several passes.
type listing struct {
	client *Client
	status string
	jobs   map[int64]Job
	// skipped has the errors of the jobs that are not in jobs, by their ID
	skipped map[int64]error
	// tooLarge is the number of jobs whose ID is not known
	tooLarge int
	requests int
	// answered is set once the server has started to send a list
	answered bool
	// maxJobs and maxRequests are the limits of all passes up to this one
	maxJobs     int
	maxRequests int
	// highest is the highest ID of the passes before the current one
	highest int64
	// missed is set if the current pass found a job that is not just newer
	missed bool
}

// read reads the list in turns from the oldest and from the newest job. Then a
// repository with very many jobs cannot hide the newest ones of all others.
//
// It returns an error if the first pass fails, or if there are no jobs because
// of a limit. Otherwise the jobs are good enough for demand, and incomplete has
// the reason why some may be missing.
//
// A server that does not answer in time is not asked again. One that was still
// sending when the time was up is, since a very large job may have been the
// reason, and the newest jobs can still arrive before it.
func (l *listing) read(ctx context.Context) (incomplete, err error) {
	listCtx, cancel := context.WithTimeout(ctx, l.client.listTimeout)
	defer cancel()
	firstCtx, cancelFirst := context.WithTimeout(ctx, l.client.listTimeout/2)
	defer cancelFirst()

	l.maxJobs, l.maxRequests = maxListJobs/2, maxListRequests/2
	onePage, limitErr := l.readPass(firstCtx, "asc")
	if limitErr != nil {
		isLimit := errors.Is(limitErr, errListLimit) || errors.Is(limitErr, context.DeadlineExceeded)
		if !isLimit || ctx.Err() != nil || !l.answered {
			return nil, limitErr
		}
	} else if onePage {
		return nil, nil
	}

	l.maxJobs, l.maxRequests = maxListJobs, maxListRequests
	incomplete = errors.New("the jobs changed too often while they were read")
	for pass := 2; pass <= maxListPasses; pass++ {
		for id := range l.jobs {
			l.highest = max(l.highest, id)
		}
		l.missed = false
		order := "desc"
		if pass%2 == 1 {
			order = "asc"
		}
		onePage, err := l.readPass(listCtx, order)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := cmp.Or(limitErr, err); err != nil {
			incomplete = err
			break
		}
		if onePage || !l.missed {
			return nil, nil
		}
	}
	if len(l.jobs) == 0 {
		return nil, incomplete
	}
	return fmt.Errorf("the list of %s Gitea jobs is incomplete: %w", l.status, incomplete), nil
}

// readPass reads all pages once. It returns whether one page certainly had all
// jobs, which is not so if it has as many as Gitea puts on a page by default.
//
// If a page is larger than the server allows, the server makes it smaller, and
// then also starts it at another job than expected. Only a full page shows that
// the server allows its size, so past the first page, which always starts at
// the first job, a page that is not full only counts if its size is proven.
func (l *listing) readPass(ctx context.Context, order string) (onePage bool, err error) {
	tooLarge := 0
	pages, offset, total := 0, 0, -1
	limit, largest, proven := pageSize, pageSize, 1
	for total < 0 || offset < total {
		if l.requests == l.maxRequests {
			return false, fmt.Errorf("%w, stopped after %d requests", errListLimit, l.requests)
		}
		l.requests++
		pages++
		count, newTotal, err := l.readPage(ctx, order, offset/limit+1, limit)
		if errors.Is(err, errTooLarge) {
			switch {
			case limit > 1 && count > 0:
				// That many jobs fit
				limit = pageLimit(offset, min(count, limit/2))
			case limit > proven && offset > 0:
				// The page may have started at another job
				limit = pageLimit(offset, limit/2)
			default:
				// The first job is too large on its own, unless it was read and
				// only the end of the answer did not fit
				if count == 0 {
					tooLarge++
				}
				offset++
				limit = pageLimit(offset, limit)
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if count == limit {
			proven = max(proven, limit)
		} else if limit > proven {
			if offset > 0 {
				largest = proven
				limit = pageLimit(offset, largest)
				continue
			}
			if count > 0 {
				// The server's own limit, unless these are all jobs
				largest, proven = count, count
			}
		}
		if count == 0 {
			break
		}
		offset += count
		total = newTotal
		limit = pageLimit(offset, min(limit*2, largest))
	}
	// Another pass can miss such a job, like any other
	l.tooLarge = max(l.tooLarge, tooLarge)
	return pages == 1 && offset < defaultPageSize, nil
}

// pageLimit returns the largest page size up to limit for which a page starts
// at offset.
func pageLimit(offset, limit int) int {
	for offset%limit != 0 {
		limit--
	}
	return limit
}

// readPage adds the jobs of a page. It returns their number and that of all
// jobs. If the page is too large, count is the number of jobs that were read.
func (l *listing) readPage(ctx context.Context, order string, page, limit int) (count, total int, err error) {
	query := url.Values{
		"status": {l.status},
		"sort":   {"id"},
		"order":  {order},
		"limit":  {strconv.Itoa(limit)},
		"page":   {strconv.Itoa(page)},
	}
	err = l.client.api(ctx, http.MethodGet, l.client.scopePath+"/jobs?"+query.Encode(), http.StatusOK, func(r *answerReader) error {
		l.answered = true
		r.left = l.client.maxJobsSize
		var err error
		count, total, err = decodeJobs(r, limit, l.add)
		if errors.Is(err, errInvalidResponse) {
			err = r.invalid()
		}
		return err
	})
	return count, total, err
}

func (l *listing) add(answer jobAnswer) error {
	job, err := answer.job()
	if errors.Is(err, errTextTooLong) {
		l.skipped[answer.ID] = fmt.Errorf("skipped Gitea job %d: %w", answer.ID, err)
		return nil
	}
	if err != nil {
		return err
	}
	if _, ok := l.jobs[job.ID]; !ok {
		if len(l.jobs) >= l.maxJobs {
			return fmt.Errorf("%w, stopped after %d jobs", errListLimit, len(l.jobs))
		}
		l.missed = l.missed || job.ID < l.highest
	}
	l.jobs[job.ID] = job
	return nil
}

// decodeJobs passes the jobs of a page to add one at a time, so that a page
// that expands to a lot of memory is noticed early. With an error, count is the
// number of jobs before it.
func decodeJobs(r io.Reader, limit int, add func(jobAnswer) error) (count, total int, err error) {
	dec := json.NewDecoder(r)
	isNext := func(want json.Delim) bool {
		token, err := dec.Token()
		return err == nil && token == want
	}

	hasJobs, total := false, -1
	if !isNext('{') {
		return 0, 0, errInvalidResponse
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return count, 0, errInvalidResponse
		}
		switch key {
		case "jobs":
			// Gitea always sends the list, even if it is empty
			if !isNext('[') {
				return count, 0, errInvalidResponse
			}
			for dec.More() {
				if count == limit {
					return count, 0, errInvalidResponse
				}
				var answer jobAnswer
				if dec.Decode(&answer) != nil {
					return count, 0, errInvalidResponse
				}
				if err := add(answer); err != nil {
					return count, 0, err
				}
				count++
			}
			if !isNext(']') {
				return count, 0, errInvalidResponse
			}
			hasJobs = true
		case "total_count":
			err = dec.Decode(&total)
		default:
			var ignored json.RawMessage
			err = dec.Decode(&ignored)
		}
		if err != nil {
			return count, 0, errInvalidResponse
		}
	}
	if !isNext('}') || !hasJobs || total < 0 {
		return count, 0, errInvalidResponse
	}
	return count, total, nil
}
