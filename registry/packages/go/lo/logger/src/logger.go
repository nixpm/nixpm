package logger

import (
	"fmt"

	"nixpm.dev/hashutil"
	"nixpm.dev/jsonfmt"
	"nixpm.dev/strutil"
)

// Event constructs a structured JSON log record with a deterministic trace_id.
func Event(service, level, message string, extra map[string]any) (string, error) {
	payload := make(map[string]any, len(extra)+4)
	for k, v := range extra {
		payload[k] = v
	}
	slug := strutil.Slugify(service)
	payload["serviceName"] = slug
	payload["logLevel"] = level
	payload["messageText"] = message
	payload["traceId"] = hashutil.ShortID(fmt.Sprintf("%s:%s:%s", slug, level, message))
	return jsonfmt.CanonicalJSON(payload)
}
