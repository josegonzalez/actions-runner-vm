package gitea

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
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
		name       string
		passes     [][]int64
		want       []int64
		incomplete bool
	}{
		// Jobs 1 to 4: job 1 ends after page 1 was read, which moves job 3 there
		{"job ends between pages", [][]int64{{1, 2, 4}, {2, 3, 4}, {2, 3, 4}}, []int64{1, 2, 3, 4}, false},
		{"new jobs in each pass", [][]int64{{1, 2, 3}, {1, 2, 3, 4}}, []int64{1, 2, 3, 4}, false},
		{"more missed jobs in each pass", [][]int64{{8, 9, 10}, {7, 9, 10}, {6, 9, 10}, {5, 9, 10}, {4, 9, 10}}, []int64{4, 5, 6, 7, 8, 9, 10}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pass := -1
			c := testClient(t, "http://gitea.example.com")
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if page == 1 {
					pass++
				}
				ids := slices.Clone(tt.passes[pass])
				if r.URL.Query().Get("order") == "desc" {
					slices.Reverse(ids)
				}
				start := min(2*(page-1), len(ids))
				return answerWith(strings.NewReader(jobsJSON(len(ids), ids[start:min(start+2, len(ids))]...))), nil
			})
			list, err := c.ListJobs(t.Context(), JobInProgress)
			if err != nil {
				t.Fatal(err)
			}
			checkJobs(t, list, tt.want...)
			if (list.Incomplete != nil) != tt.incomplete {
				t.Errorf("Expected incomplete to be %v, got %v", tt.incomplete, list.Incomplete)
			}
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

// TestListJobsInterrupted checks that the jobs of a full pass are not thrown
// away if the time is up in a later one.
func TestListJobsInterrupted(t *testing.T) {
	for _, tt := range []struct {
		name    string
		request int
		cancel  bool
		valid   bool
	}{
		{"time is up in the first request", 1, false, false},
		{"time is up in the first pass", 2, false, true},
		{"time is up in the second pass", 3, false, true},
		{"canceled in the second pass", 3, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := testClient(t, "http://gitea.example.com")
			serve := (&jobServer{maxPage: 2, jobs: []string{jobJSON(1, ""), jobJSON(2, ""), jobJSON(3, "")}}).roundTrip
			requests := 0
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if requests < tt.request {
					return serve(r)
				}
				if tt.cancel {
					cancel()
					return nil, r.Context().Err()
				}
				return nil, context.DeadlineExceeded
			})
			list, err := c.ListJobs(ctx, JobInProgress)
			if !tt.valid {
				if err == nil {
					t.Errorf("Expected an error, got %+v", list)
				}
				// A server that does not answer is not asked again
				if requests != tt.request {
					t.Errorf("Expected %d requests, got %d", tt.request, requests)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.request == 2 {
				checkJobs(t, list, 1, 2)
			} else {
				checkJobs(t, list, 1, 2, 3)
			}
			if !errors.Is(list.Incomplete, context.DeadlineExceeded) {
				t.Errorf("Expected the list to be incomplete because of the time, got %v", list.Incomplete)
			}
		})
	}
}

// TestListJobsSlowBody checks that the jobs of earlier pages are kept if the
// time is up while a page arrives. Which error the reader then gets is random,
// so it takes several tries.
func TestListJobsSlowBody(t *testing.T) {
	f := newFakeGitea(t, map[string]http.HandlerFunc{
		listRequest: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "1" {
				_, _ = io.WriteString(w, jobsJSON(3, 1, 2))
				return
			}
			_, _ = io.WriteString(w, `{"jobs":[{"steps":"`)
			for chunk := strings.Repeat("x", 64<<10); r.Context().Err() == nil; time.Sleep(time.Millisecond) {
				if _, err := io.WriteString(w, chunk); err != nil {
					return
				}
			}
		},
	})
	for range 40 {
		c := testClient(t, f.URL)
		c.timeout, c.listTimeout, c.maxJobsSize = time.Hour, time.Hour, 1<<30
		transport := c.http.Transport
		c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			// Only applies to the requests after the first one
			c.timeout = 10 * time.Millisecond
			return transport.RoundTrip(r)
		})
		list, err := c.ListJobs(t.Context(), JobQueued)
		if err != nil {
			t.Fatal(err)
		}
		checkJobs(t, list, 1, 2)
		if !errors.Is(list.Incomplete, context.DeadlineExceeded) {
			t.Fatalf("Expected the list to be incomplete because of the time, got %v", list.Incomplete)
		}
	}
}

// slowBody sends the start of an answer, and is then too slow for the request.
type slowBody struct {
	io.Reader
	ctx context.Context
}

func (b slowBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == nil {
		return n, nil
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

// TestListJobsSlowFirstPage checks that a large job that does not arrive in time
// does not hide newer jobs, but that a server that does not answer is only
// asked once.
func TestListJobsSlowFirstPage(t *testing.T) {
	const large = `{"steps":"xxx`
	for _, tt := range []struct {
		name string
		// The start of the answer for each order, or none if there is no answer
		answers  map[string]string
		want     []int64
		requests int
	}{
		{"oldest job is slow", map[string]string{
			"asc":  `{"jobs":[` + large,
			"desc": `{"jobs":[` + jobJSON(2, "") + "," + large,
		}, []int64{2}, 2},
		{"all jobs are slow", map[string]string{"asc": `{"jobs":[` + large, "desc": `{"jobs":[` + large}, nil, 2},
		{"no answer", nil, nil, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			c := testClient(t, "http://gitea.example.com")
			c.timeout = 10 * time.Millisecond
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				answer, ok := tt.answers[r.URL.Query().Get("order")]
				if !ok {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return answerWith(slowBody{strings.NewReader(answer), r.Context()}), nil
			})
			list, err := c.ListJobs(t.Context(), JobQueued)
			if requests != tt.requests {
				t.Errorf("Expected %d requests, got %d", tt.requests, requests)
			}
			if tt.want == nil {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Expected a timeout, got %+v and error %v", list, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkJobs(t, list, tt.want...)
			if !errors.Is(list.Incomplete, context.DeadlineExceeded) {
				t.Errorf("Expected the list to be incomplete because of the time, got %v", list.Incomplete)
			}
		})
	}
}

// TestListJobsFullPage checks that a list is read again if its only page is
// full, since a job may have moved there from the next one.
func TestListJobsFullPage(t *testing.T) {
	for _, tt := range []struct{ jobs, requests, want int }{
		{defaultPageSize - 1, 1, defaultPageSize - 1},
		{defaultPageSize, 3, defaultPageSize + 1},
	} {
		t.Run(fmt.Sprintf("%d jobs", tt.jobs), func(t *testing.T) {
			server := &jobServer{maxPage: defaultPageSize}
			for id := range int64(tt.jobs) {
				server.jobs = append(server.jobs, jobJSON(id+2, ""))
			}
			requests := 0
			c := testClient(t, "http://gitea.example.com")
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if requests == 2 {
					// The first request missed job 1, which is not new
					server.jobs = append([]string{jobJSON(1, "")}, server.jobs[:tt.jobs-1]...)
				}
				return server.roundTrip(r)
			})
			list, err := c.ListJobs(t.Context(), JobQueued)
			if err != nil {
				t.Fatal(err)
			}
			if len(list.Jobs) != tt.want {
				t.Errorf("Expected %d jobs, got %d", tt.want, len(list.Jobs))
			}
			if requests != tt.requests {
				t.Errorf("Expected %d requests, got %d", tt.requests, requests)
			}
		})
	}
}

// TestListJobsLargeJob checks that a job that is too large is skipped after few
// requests, since each of them reads as much as is allowed.
func TestListJobsLargeJob(t *testing.T) {
	const maxSize = 40000
	for before, want := range []int{2, 4} {
		sizes := make([]int, before+2)
		sizes[before] = 2 * maxSize
		requests := 0
		server := &jobServer{maxPage: 50}
		for i, size := range sizes {
			server.jobs = append(server.jobs, largeJobJSON(int64(i+1), size))
		}
		c := testClient(t, "http://gitea.example.com")
		c.maxJobsSize = maxSize
		c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests++
			return server.roundTrip(r)
		})
		l := listing{client: c, jobs: map[int64]Job{}, maxJobs: maxListJobs, maxRequests: maxListRequests}
		if _, err := l.readPass(t.Context(), "asc"); err != nil {
			t.Fatal(err)
		}
		if len(l.jobs) != before+1 || l.tooLarge != 1 || requests != want {
			t.Errorf("Expected %d jobs and one that is too large in %d requests, got %d and %d in %d", before+1, want, len(l.jobs), l.tooLarge, requests)
		}
	}
}

// jobServer lists jobs like Gitea, which uses its own maximum if a page is
// asked for that is larger, also to find out where the page starts.
type jobServer struct {
	maxPage int
	jobs    []string
}

func (s *jobServer) roundTrip(r *http.Request) (*http.Response, error) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	limit = min(limit, s.maxPage)
	jobs := slices.Clone(s.jobs)
	if r.URL.Query().Get("order") == "desc" {
		slices.Reverse(jobs)
	}
	start := min((page-1)*limit, len(jobs))
	return answerWith(strings.NewReader(pageJSON(len(jobs), jobs[start:min(start+limit, len(jobs))]...))), nil
}

func largeJobJSON(id int64, size int) string {
	return strings.Replace(jobJSON(id, ""), `"id"`, `"steps":"`+strings.Repeat("x", size)+`","id"`, 1)
}

// checkLargeJobs lists jobs with steps of the given sizes, with room for
// maxSize bytes of steps in an answer, and expects all but those that are larger.
func checkLargeJobs(t *testing.T, maxPage, maxSize int, sizes []int) {
	t.Helper()
	server := &jobServer{maxPage: maxPage}
	var want []int64
	for i, size := range sizes {
		id := int64(i + 1)
		server.jobs = append(server.jobs, largeJobJSON(id, size))
		if size < maxSize {
			want = append(want, id)
		}
	}
	c := testClient(t, "http://gitea.example.com")
	// Room for the rest of an answer with one job
	c.maxJobsSize = maxSize + 500
	c.http.Transport = roundTripFunc(server.roundTrip)

	// Each pass must be complete on its own, not just all of them together
	for _, order := range []string{"asc", "desc"} {
		l := listing{client: c, status: JobInProgress, jobs: map[int64]Job{}, maxJobs: maxListJobs, maxRequests: maxListRequests}
		if _, err := l.readPass(t.Context(), order); err != nil {
			t.Fatal(err)
		}
		if len(l.jobs) != len(want) || l.tooLarge != len(sizes)-len(want) {
			t.Errorf("Expected %d jobs and %d that are too large from one %s pass, got %d and %d", len(want), len(sizes)-len(want), order, len(l.jobs), l.tooLarge)
		}
	}

	list, err := c.ListJobs(t.Context(), JobInProgress)
	if err != nil {
		t.Fatal(err)
	}
	if list.Incomplete != nil {
		t.Errorf("Expected a complete list, got %v", list.Incomplete)
	}
	checkJobs(t, list, want...)
	if len(list.Skipped) != len(sizes)-len(want) {
		t.Errorf("Expected %d skipped jobs, got %v", len(sizes)-len(want), list.Skipped)
	}
	for _, err := range list.Skipped {
		if !errors.Is(err, errTooLarge) {
			t.Errorf("Expected an error for a job that is too large, got %v", err)
		}
	}
}

// TestListJobsLargePages checks that large jobs are read in smaller pages, and
// that a job that is too large on its own does not hide the others.
func TestListJobsLargePages(t *testing.T) {
	const maxSize = 40000
	const tooLarge = 2 * maxSize
	for _, tt := range []struct {
		name           string
		maxPage, total int
		large          map[int]int
	}{
		{"first page too large", 50, 150, map[int]int{0: 30000, 1: 30000}},
		// At offset 64, a page of 64 jobs would start at job 51 and seem to be the last
		{"first page too large and a short last page", 50, 110, map[int]int{0: 30000, 1: 30000}},
		{"first job skipped", 50, 150, map[int]int{0: tooLarge}},
		{"later pages too large", 30, 60, map[int]int{19: 30000, 20: 30000, 39: tooLarge}},
		{"last job skipped", 50, 60, map[int]int{59: tooLarge}},
		// At offset 8, a page of 4 jobs would start at the large job 5 again
		{"later page starts at a large job", 2, 12, map[int]int{1: tooLarge, 4: tooLarge}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sizes := make([]int, tt.total)
			for i, size := range tt.large {
				sizes[i] = size
			}
			checkLargeJobs(t, tt.maxPage, maxSize, sizes)
		})
	}
}

// TestListJobsSizeLimits checks that a job that was read is never skipped,
// wherever in the answer the size limit is reached.
func TestListJobsSizeLimits(t *testing.T) {
	var jobs []string
	for id := range int64(4) {
		jobs = append(jobs, jobJSON(id+1, ""))
	}
	for _, maxPage := range []int{1, 2, 3, 50} {
		server := &jobServer{maxPage: maxPage, jobs: jobs}
		// From the first limit with which a job can be read
		for size := len(`{"jobs":[` + jobs[0]); size <= len(pageJSON(len(jobs), jobs...)); size++ {
			t.Run(fmt.Sprintf("pages of %d jobs and %d bytes", maxPage, size), func(t *testing.T) {
				c := testClient(t, "http://gitea.example.com")
				c.maxJobsSize = size
				c.http.Transport = roundTripFunc(server.roundTrip)
				list, err := c.ListJobs(t.Context(), JobQueued)
				if err != nil {
					t.Fatal(err)
				}
				checkJobs(t, list, 1, 2, 3, 4)
				if len(list.Skipped) != 0 || list.Incomplete != nil {
					t.Errorf("Expected a complete list, got skipped jobs %v and %v", list.Skipped, list.Incomplete)
				}
			})
		}
	}
}

// TestListJobsRandom compares the result with the server's jobs for many
// combinations of page and job sizes.
func TestListJobsRandom(t *testing.T) {
	const maxSize = 4000
	for seed := range uint64(40) {
		random := rand.New(rand.NewPCG(seed, 0))
		maxPage := 1 + random.IntN(2*pageSize)
		if random.IntN(2) == 0 {
			maxPage = 1 + random.IntN(12)
		}
		sizes := make([]int, random.IntN(130))
		largeShare := random.IntN(4)
		for i := range sizes {
			if random.IntN(10) < largeShare {
				sizes[i] = []int{1000, 2500, 3500, 2 * maxSize}[random.IntN(4)]
			}
		}
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) { checkLargeJobs(t, maxPage, maxSize, sizes) })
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
		list, err := c.ListJobs(t.Context(), JobQueued)
		if err != nil {
			t.Fatal(err)
		}
		checkJobs(t, list, 1)
		if !errors.Is(list.Incomplete, errListLimit) {
			t.Errorf("Expected an incomplete list, got %v", list.Incomplete)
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
}

// TestListJobsFlood checks that a repository with too many jobs hides neither
// older nor newer jobs of others.
func TestListJobsFlood(t *testing.T) {
	server := &jobServer{maxPage: 50}
	for id := range int64(maxListJobs + 5000) {
		server.jobs = append(server.jobs, jobJSON(id+1, ""))
	}
	c := testClient(t, "http://gitea.example.com")
	c.listTimeout = time.Hour
	c.http.Transport = roundTripFunc(server.roundTrip)
	list, err := c.ListJobs(t.Context(), JobQueued)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(list.Incomplete, errListLimit) {
		t.Errorf("Expected an incomplete list, got %v", list.Incomplete)
	}
	if len(list.Jobs) != maxListJobs || list.Jobs[0].ID != 1 || list.Jobs[len(list.Jobs)-1].ID != maxListJobs+5000 {
		t.Errorf("Expected %d jobs with the oldest and the newest, got %d from %d to %d", maxListJobs, len(list.Jobs), list.Jobs[0].ID, list.Jobs[len(list.Jobs)-1].ID)
	}
}

// TestListJobsLongTexts checks that a job with a text that is too long to keep
// is skipped, and that it does not affect others.
func TestListJobsLongTexts(t *testing.T) {
	long := strings.Repeat("x", maxNameLength+1)
	job := jobJSON(2, "")
	jobs := []string{
		jobJSON(1, ""),
		strings.Replace(job, `"queued"`, `"`+long+`"`, 1),
		strings.Replace(jobJSON(3, ""), `"id"`, `"conclusion":"`+long+`","id"`, 1),
		strings.Replace(jobJSON(4, ""), `"id"`, `"runner_name":"`+long+`","id"`, 1),
		strings.Replace(jobJSON(5, ""), "org1", strings.Repeat("x", maxRepositoryLength), 1),
		strings.Replace(jobJSON(6, ""), `"id"`, `"name":"`+long+`","id"`, 1),
	}
	f := newFakeGitea(t, map[string]http.HandlerFunc{listRequest: respond(http.StatusOK, pageJSON(len(jobs), jobs...))})
	list, err := testClient(t, f.URL).ListJobs(t.Context(), JobQueued)
	if err != nil {
		t.Fatal(err)
	}
	checkJobs(t, list, 1, 6)
	if got := len([]rune(list.Jobs[1].Name)); got != maxNameLength {
		t.Errorf("Expected a name with %d characters, got %d", maxNameLength, got)
	}
	if len(list.Skipped) != 4 {
		t.Errorf("Expected 4 skipped jobs, got %v", list.Skipped)
	}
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
