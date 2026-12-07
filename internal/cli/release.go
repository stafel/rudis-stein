package cli

import (
	"time"

	"github.com/rudisstein/shop-sim/internal/clock"
	"github.com/rudisstein/shop-sim/internal/model"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/timeline"
)

// baseVersions is what each service is running when the story starts. The
// numbers are per service on purpose: a single global version on every resource
// is the same tell as no version at all - a mail server, a Postgres and a GitLab
// never share a release number.
var baseVersions = map[string]string{
	model.ServiceShopWeb:    "v1.3.9",
	model.ServiceShopAPI:    "v1.3.9",
	model.ServiceCatalog:    "v1.3.9",
	model.ServiceCart:       "v1.3.9",
	model.ServiceCheckout:   "v1.3.9",
	model.ServiceCustomer:   "v1.3.9",
	model.ServiceMailRelay:  "v1.2.3",
	model.ServiceMail01:     "3.7.4",  // Postfix
	model.ServicePostgres:   "16.4",   // PostgreSQL
	model.ServiceDelivery:   "17.5.1", // GitLab
	model.ServiceTicketing:  "6.4.1",  // Zammad
	model.ServiceNewsletter: "v1.3.9",
}

// releaseVersions reports which version a service was running at an instant, so
// the resource carries it and a deploy becomes visible to a metric query.
//
// Only one release happens in the story: the newsletter worker goes to the new
// version when its pipeline rolls out. That is the transition the exercise
// needs, because it is the change that introduced the bulk send - and the point
// of putting service.version on the resource is that a student can see every
// series of that service switch at the same scrape.
func releaseVersions(clk *clock.Clock, tl *timeline.Timeline, sc *scenario.Scenario) func(string, time.Time) string {
	deployAt := time.Time{}
	for _, seg := range tl.Segments {
		if seg.Phase.ID == "deploy" {
			deployAt = clk.Timestamp(seg.Start)
			break
		}
	}
	deployed := sc.Cast.DeployVersion
	if deployed == "" {
		deployed = "v1.4.0"
	}

	return func(service string, at time.Time) string {
		if service == model.ServiceNewsletter && !deployAt.IsZero() && !at.IsZero() && !at.Before(deployAt) {
			return deployed
		}
		if v, ok := baseVersions[service]; ok {
			return v
		}
		return "v1.3.9"
	}
}
