package dashboard

import (
	"errors"
	"net/http"

	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/internal/usage"
)

type usagePage struct {
	*usage.Report
	Total   usage.Usage
	Periods []usagePeriod
}

// Shortened reports whether arvm does not have the jobs of the whole period.
func (p usagePage) Shortened() bool { return p.CoveredSince.After(p.Since) }

// usagePeriod is a period that the page offers.
type usagePeriod struct {
	Label  string
	Since  string
	Active bool
}

var usagePeriods = []usagePeriod{{Label: "24 hours", Since: "24h"}, {Label: "7 days", Since: "7d"}, {Label: "30 days", Since: "30d"}}

func (d *Dashboard) handleUsage(w http.ResponseWriter, r *http.Request) {
	// Like on the job page, an invalid since falls back to the default
	period, err := duration.Parse(r.URL.Query().Get("since"))
	if err != nil {
		period = usage.DefaultPeriod
	}
	report, err := d.deps.Usage.Report(r.Context(), period, "")
	if errors.Is(err, usage.ErrBusy) {
		d.renderError(w, r, http.StatusServiceUnavailable, "Try again", "Another usage report is being made. Try again.")
		return
	}
	if err != nil {
		d.serverError(w, r, err.Error())
		return
	}
	page := usagePage{Report: report, Total: report.Total()}
	for _, p := range usagePeriods {
		offered, _ := duration.Parse(p.Since)
		p.Active = offered == period
		page.Periods = append(page.Periods, p)
	}
	d.render(w, r, http.StatusOK, "usage", "Usage", "usage", page)
}
