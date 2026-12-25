package gitea

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const listRequest = "GET /api/v1/orgs/org1/actions/jobs"

func jobJSON(id int64, address string) string {
	return fmt.Sprintf(`{"id":%d,"url":"%s/api/v1/repos/org1/repo1/actions/jobs/%d","status":"queued","labels":["linux"],"runner_id":42,"started_at":"1970-01-01T00:00:00Z"}`, id, address, id)
}

func pageJSON(total int, jobs ...string) string {
	return fmt.Sprintf(`{"jobs":[%s],"total_count":%d}`, strings.Join(jobs, ","), total)
}

func jobsJSON(total int, ids ...int64) string {
	var jobs []string
	for _, id := range ids {
		jobs = append(jobs, jobJSON(id, "http://other.example.com"))
	}
	return pageJSON(total, jobs...)
}

func checkJobs(t *testing.T, list *JobList, want ...int64) {
	t.Helper()
	var got []int64
	for _, job := range list.Jobs {
		got = append(got, job.ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("Expected jobs %v, got %v", want, got)
	}
}

// TestListJobsPages checks that all pages are read when the server's pages are
// smaller than asked for, and that a job on two pages is returned once.
func TestListJobsPages(t *testing.T) {
	pages := map[string]string{"1": jobsJSON(5, 3, 7), "2": jobsJSON(5, 7, 9), "3": jobsJSON(5, 12)}
	f := newFakeGitea(t, map[string]http.HandlerFunc{
		listRequest: func(w http.ResponseWriter, r *http.Request) {
			if got := r.URL.Query().Get("status"); got != JobQueued {
				t.Errorf("Expected status queued, got %q", got)
			}
			// Following this link would send the token to another server
			w.Header().Set("Link", `<http://other.example.com/api/v1/orgs/org1/actions/jobs?page=2>; rel="next"`)
			_, _ = io.WriteString(w, pages[r.URL.Query().Get("page")])
		},
	})

	list, err := testClient(t, f.URL).ListJobs(t.Context(), JobQueued)
	if err != nil {
		t.Fatal(err)
	}
	checkJobs(t, list, 3, 7, 9, 12)
	for _, job := range list.Jobs {
		if job.Repository != "org1/repo1" || !slices.Equal(job.Labels, []string{"linux"}) || !job.StartedAt.IsZero() {
			t.Errorf("Unexpected job %+v", job)
		}
	}
	// Two passes, since the list has more than one page
	f.checkRequests(t, slices.Repeat([]string{listRequest}, 6)...)
}

// TestListJobsChanging checks that a job is found that moved to a page which
// was already read, because another job ended.
func TestListJobsChanging(t *testing.T) {
	for _, tt := range []struct {
		name   string
		passes [][]int64
		want   []int64
	}{
		// Job 3 is on page 2 while page 1 is read, and on page 1 afterwards
		{"job ends between pages", [][]int64{{1, 2, 4}, {2, 3, 4}, {2, 3, 4}}, []int64{1, 2, 3, 4}},
		{"new jobs in each pass", [][]int64{{1, 2, 3}, {1, 2, 3, 4}}, []int64{1, 2, 3, 4}},
		{"more missed jobs in each pass", [][]int64{{8, 9, 10}, {7, 9, 10}, {6, 9, 10}, {5, 9, 10}, {4, 9, 10}, {4, 9, 10}}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pass := -1
			c := testClient(t, "http://gitea.example.com")
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if page == 1 {
					pass++
				}
				ids := tt.passes[pass]
				start := min(2*(page-1), len(ids))
				return answerWith(strings.NewReader(jobsJSON(len(ids), ids[start:min(start+2, len(ids))]...))), nil
			})
			list, err := c.ListJobs(t.Context(), JobInProgress)
			if tt.want == nil {
				if err == nil {
					t.Errorf("Expected an error, got %+v", list)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkJobs(t, list, tt.want...)
			if pass != len(tt.passes)-1 {
				t.Errorf("Expected %d passes, got %d", len(tt.passes), pass+1)
			}
		})
	}
}

func answerWith(body io.Reader) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body)}
}

// TestListJobsInvalid checks that an answer that is not Gitea's does not look
// like an empty list, which would remove all demand.
func TestListJobsInvalid(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		valid      bool
	}{
		{"no jobs", `{"jobs":[],"total_count":0}`, true},
		// The jobs ended after they were counted
		{"no jobs with a high total", `{"jobs":[],"total_count":1000000}`, true},
		{"html", "<html>", false},
		{"no list", "{}", false},
		{"null", `{"jobs":null,"total_count":0}`, false},
		{"no total", `{"jobs":[]}`, false},
		{"cut off", `{"jobs":[],"total_count":0`, false},
		{"job without url", `{"jobs":[{"id":1}],"total_count":1}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeGitea(t, map[string]http.HandlerFunc{listRequest: respond(http.StatusOK, tt.body)})
			list, err := testClient(t, f.URL).ListJobs(t.Context(), JobQueued)
			if (err == nil) != tt.valid || (list != nil && len(list.Jobs) != 0) {
				t.Errorf("Expected valid to be %v, got %+v and error %v", tt.valid, list, err)
			}
			f.checkRequests(t, listRequest)
		})
	}
}

// TestListJobsLongLabels checks that a job with huge labels does not affect
// others, and that its runner is still known.
func TestListJobsLongLabels(t *testing.T) {
	long := strings.Replace(jobJSON(2, "http://other.example.com"), `"linux"`, `"linux","`+strings.Repeat("x", maxLabelsSize)+`"`, 1)
	f := newFakeGitea(t, map[string]http.HandlerFunc{
		listRequest: respond(http.StatusOK, pageJSON(2, jobJSON(1, "http://other.example.com"), long)),
	})
	list, err := testClient(t, f.URL).ListJobs(t.Context(), JobQueued)
	if err != nil {
		t.Fatal(err)
	}
	checkJobs(t, list, 1, 2)
	if job := list.Jobs[0]; job.LabelsTooLong || len(job.Labels) != 1 {
		t.Errorf("Expected job 1 with its label, got %+v", job)
	}
	if job := list.Jobs[1]; !job.LabelsTooLong || len(job.Labels) != 0 || job.RunnerID != 42 {
		t.Errorf("Expected job 2 with its runner and without labels, got %+v", job)
	}
}

// TestListJobsLargePages checks that large jobs are read in smaller pages, and
// that a job that is too large on its own does not hide the others.
func TestListJobsLargePages(t *testing.T) {
	c := testClient(t, "http://gitea.example.com")
	c.maxJobsSize = 5000
	var jobs []string
	var want []int64
	for id := int64(1); id <= 60; id++ {
		job := jobJSON(id, "http://other.example.com")
		switch id {
		case 20, 21:
			// Only fit into a page of their own
			job = strings.Replace(job, `"id"`, `"steps":"`+strings.Repeat("x", 4000)+`","id"`, 1)
		case 40:
			job = strings.Replace(job, `"id"`, `"steps":"`+strings.Repeat("x", 6000)+`","id"`, 1)
		}
		if id != 40 {
			want = append(want, id)
		}
		jobs = append(jobs, job)
	}
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		// The server's own limit
		limit = min(limit, 30)
		start := min((page-1)*limit, len(jobs))
		return answerWith(strings.NewReader(pageJSON(len(jobs), jobs[start:min(start+limit, len(jobs))]...))), nil
	})

	list, err := c.ListJobs(t.Context(), JobInProgress)
	if err != nil {
		t.Fatal(err)
	}
	checkJobs(t, list, want...)
	if len(list.Skipped) != 1 || !errors.Is(list.Skipped[0], errTooLarge) {
		t.Errorf("Expected an error for the job that is too large, got %v", list.Skipped)
	}
}

// repeatReader returns the same text without end and counts what was read.
type repeatReader struct {
	prefix, text string
	rest         string
	read         int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.rest == "" {
		r.rest, r.prefix = r.prefix+r.text, ""
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	r.read += n
	return n, nil
}

// TestListJobsEndless checks that a server cannot keep a listing busy.
func TestListJobsEndless(t *testing.T) {
	for name, text := range map[string]string{
		"invalid jobs":             "{},",
		"more jobs than asked for": jobJSON(1, "http://other.example.com") + ",",
	} {
		t.Run(name, func(t *testing.T) {
			body := &repeatReader{prefix: `{"jobs":[`, text: text}
			c := testClient(t, "http://gitea.example.com")
			c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return answerWith(body), nil })
			if _, err := c.ListJobs(t.Context(), JobQueued); err == nil {
				t.Error("Expected an error")
			}
			if body.read > 1<<20 {
				t.Errorf("Expected the listing to stop early, but it read %d bytes", body.read)
			}
		})
	}

	t.Run("pages", func(t *testing.T) {
		requests := 0
		c := testClient(t, "http://gitea.example.com")
		c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			requests++
			if requests > maxListRequests {
				t.Fatalf("Expected at most %d requests", maxListRequests)
			}
			return answerWith(strings.NewReader(jobsJSON(1<<30, 1))), nil
		})
		if _, err := c.ListJobs(t.Context(), JobQueued); err == nil {
			t.Error("Expected an error")
		}
	})

	t.Run("time", func(t *testing.T) {
		c := testClient(t, "http://gitea.example.com")
		c.timeout, c.listTimeout = time.Hour, 10*time.Millisecond
		c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		if _, err := c.ListJobs(t.Context(), JobQueued); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Expected a timeout, got %v", err)
		}
	})

	t.Run("jobs", func(t *testing.T) {
		l := listing{jobs: map[int64]Job{}}
		for id := range int64(maxListJobs) {
			if err := l.add(Job{ID: id + 1}); err != nil {
				t.Fatal(err)
			}
		}
		if err := l.add(Job{ID: maxListJobs + 1}); err == nil {
			t.Error("Expected an error for too many jobs")
		}
	})
}

// TestGetJobOtherHost checks that a job is fetched from gitea.url, also if both
// addresses have different paths.
func TestGetJobOtherHost(t *testing.T) {
	const list, get = "GET /git/api/v1/orgs/org1/actions/jobs", "GET /git/api/v1/repos/org1/repo1/actions/jobs/7"
	f := newFakeGitea(t, map[string]http.HandlerFunc{
		list: respond(http.StatusOK, pageJSON(1, jobJSON(7, "https://other.example.com/sub"))),
		get: respond(http.StatusOK,
			`{"id":7,"url":"https://other.example.com/sub/api/v1/repos/org1/repo1/actions/jobs/7","status":"completed","conclusion":"success","runner_id":42}`),
	})
	c := testClient(t, f.URL+"/git/")
	jobs, err := c.ListJobs(t.Context(), JobQueued)
	if err != nil {
		t.Fatal(err)
	}
	job, err := c.GetJob(t.Context(), jobs.Jobs[0].Repository, jobs.Jobs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != JobCompleted || job.Conclusion != "success" || job.RunnerID != 42 || job.RunnerName != "" || job.Repository != "org1/repo1" {
		t.Errorf("Unexpected job %+v", job)
	}
	f.checkRequests(t, list, get)
}
