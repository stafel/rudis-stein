package cli

import (
	"time"

	"github.com/rudisstein/shop-sim/internal/clock"
	"github.com/rudisstein/shop-sim/internal/model"
	"github.com/rudisstein/shop-sim/internal/scenario"
	"github.com/rudisstein/shop-sim/internal/timeline"
)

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
		return model.BaseVersion(service)
	}
}
