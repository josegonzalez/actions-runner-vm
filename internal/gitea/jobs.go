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
)

const (
	// pageSize is lowered by the server if its own limit is smaller
	pageSize = 100
	// maxLabelsSize is far above the labels of any pool. Without it, the users
	// of one repository could fill arvm's memory.
	maxLabelsSize = 1 << 10
	maxNameLength = 255

	// The limits of one listing, over all of its passes
	listTimeout     = time.Minute
	maxListPasses   = 5
	maxListRequests = 1000
	maxListJobs     = 20000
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
	// Skipped has an error for each job that is too large to read. Its ID and
	// runner are not known, so a runner without a job in Jobs may have it.
	Skipped []error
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

	// Only the path counts, since Gitea may know itself by another address. It
	// ends in /repos/{owner}/{name}/actions/jobs/{id}.
	if u, err := url.Parse(a.URL); err == nil {
		parts := strings.Split(u.Path, "/")
		if n := len(parts); n >= 6 && parts[n-6] == "repos" && parts[n-3] == "actions" && parts[n-2] == "jobs" {
			repository := parts[n-5] + "/" + parts[n-4]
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
		err = c.confirmGone(ctx, path)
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
// because of a single list. Jobs can also be in the list although their status
// has changed since.
func (c *Client) ListJobs(ctx context.Context, status string) (*JobList, error) {
	ctx, cancel := context.WithTimeout(ctx, c.listTimeout)
	defer cancel()
	l := listing{client: c, status: status, jobs: map[int64]Job{}}
	if err := l.read(ctx); err != nil {
		return nil, fmt.Errorf("failed to list %s Gitea jobs: %w", status, err)
	}
	jobs := slices.SortedFunc(maps.Values(l.jobs), func(a, b Job) int { return cmp.Compare(a.ID, b.ID) })
	return &JobList{Jobs: jobs, Skipped: l.skipped}, nil
}

// listing collects the jobs of several passes.
type listing struct {
	client   *Client
	status   string
	jobs     map[int64]Job
	skipped  []error
	requests int
	// highest is the highest ID of the passes before the current one
	highest int64
	// missed is set if the current pass found a job that is not just newer
	missed bool
}

func (l *listing) read(ctx context.Context) error {
	for pass := 1; pass <= maxListPasses; pass++ {
		l.missed = false
		pages, err := l.readPass(ctx)
		if err != nil {
			return err
		}
		if pages <= 1 || (pass > 1 && !l.missed) {
			return nil
		}
		for id := range l.jobs {
			l.highest = max(l.highest, id)
		}
	}
	return errors.New("the jobs changed too often while they were read")
}

// readPass reads all pages once and returns their number.
func (l *listing) readPass(ctx context.Context) (int, error) {
	var skipped []error
	pages, offset, total := 0, 0, -1
	limit, largest := pageSize, pageSize
	for total < 0 || offset < total {
		if l.requests == maxListRequests {
			return 0, fmt.Errorf("the list has too many pages, stopped after %d requests", maxListRequests)
		}
		l.requests++
		pages++
		count, newTotal, err := l.readPage(ctx, offset/limit+1, limit)
		if errors.Is(err, errTooLarge) {
			if limit > 1 {
				limit = pageLimit(offset, limit/2)
				continue
			}
			skipped = append(skipped, fmt.Errorf("skipped job %d of the list of %s Gitea jobs: %w", offset+1, l.status, err))
			offset++
			continue
		}
		if err != nil {
			return 0, err
		}
		if count == 0 {
			break
		}
		if count < limit {
			// The server uses smaller pages than asked for, or this is the last one
			largest = count
		}
		offset += count
		total = newTotal
		limit = pageLimit(offset, min(limit*2, largest))
	}
	// Another pass can miss such a job, like any other
	if len(skipped) > len(l.skipped) {
		l.skipped = skipped
	}
	return pages, nil
}

// pageLimit returns the largest page size up to limit for which a page starts
// at offset.
func pageLimit(offset, limit int) int {
	for offset%limit != 0 {
		limit--
	}
	return limit
}

// readPage adds the jobs of a page. It returns their number and that of all jobs.
func (l *listing) readPage(ctx context.Context, page, limit int) (count, total int, err error) {
	query := url.Values{
		"status": {l.status},
		"sort":   {"id"},
		"order":  {"asc"},
		"limit":  {strconv.Itoa(limit)},
		"page":   {strconv.Itoa(page)},
	}
	err = l.client.api(ctx, http.MethodGet, l.client.scopePath+"/jobs?"+query.Encode(), http.StatusOK, func(r *answerReader) error {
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

func (l *listing) add(job Job) error {
	if _, ok := l.jobs[job.ID]; !ok {
		if len(l.jobs) == maxListJobs {
			return fmt.Errorf("there are more than %d jobs", maxListJobs)
		}
		l.missed = l.missed || job.ID < l.highest
	}
	l.jobs[job.ID] = job
	return nil
}

// decodeJobs passes the jobs of a page to add one at a time, so that a page
// that expands to a lot of memory is noticed early.
func decodeJobs(r io.Reader, limit int, add func(Job) error) (count, total int, err error) {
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
			return 0, 0, errInvalidResponse
		}
		switch key {
		case "jobs":
			// Gitea always sends the list, even if it is empty
			if !isNext('[') {
				return 0, 0, errInvalidResponse
			}
			for dec.More() {
				if count == limit {
					return 0, 0, errInvalidResponse
				}
				var answer jobAnswer
				if dec.Decode(&answer) != nil {
					return 0, 0, errInvalidResponse
				}
				job, err := answer.job()
				if err != nil {
					return 0, 0, err
				}
				if err := add(job); err != nil {
					return 0, 0, err
				}
				count++
			}
			if !isNext(']') {
				return 0, 0, errInvalidResponse
			}
			hasJobs = true
		case "total_count":
			err = dec.Decode(&total)
		default:
			var ignored json.RawMessage
			err = dec.Decode(&ignored)
		}
		if err != nil {
			return 0, 0, errInvalidResponse
		}
	}
	if !isNext('}') || !hasJobs || total < 0 {
		return 0, 0, errInvalidResponse
	}
	return count, total, nil
}
