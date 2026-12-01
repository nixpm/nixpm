package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

type ageViolation struct {
	ID          string
	Ecosystem   string
	Name        string
	Version     string
	PublishedAt int64
	Age         time.Duration
}

func formatHumanAge(d time.Duration) string {
	if d < 0 {
		return "0m (future timestamp)"
	}
	if d >= 48*time.Hour {
		days := int(d / (24 * time.Hour))
		remHours := int((d % (24 * time.Hour)) / time.Hour)
		if remHours == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd %dh", days, remHours)
	}
	if d >= time.Hour {
		hours := int(d / time.Hour)
		remMins := int((d % time.Hour) / time.Minute)
		if remMins == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh %dm", hours, remMins)
	}
	mins := int(d / time.Minute)
	if mins < 1 {
		return "<1m"
	}
	return fmt.Sprintf("%dm", mins)
}

func parsePublishedAtValue(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("published-at timestamp cannot be negative: %q", raw)
		}
		return n, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.Unix(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix(), nil
	}
	return 0, fmt.Errorf("invalid published-at %q (expected Unix epoch seconds or RFC3339 timestamp)", raw)
}

func findMinReleaseAgeViolations(
	pkgs []*nix.PkgManifest,
	sec manifest.SecurityConfig,
	minAge time.Duration,
	now time.Time,
) []ageViolation {
	if minAge <= 0 {
		return nil
	}
	var violations []ageViolation
	for _, pm := range pkgs {
		if pm == nil || pm.Meta.PublishedAt <= 0 {
			continue
		}
		if sec.IsExcludedFromMinAge(pm.Ecosystem, pm.Name, pm.Version) {
			continue
		}
		pubTime := time.Unix(pm.Meta.PublishedAt, 0).UTC()
		age := now.Sub(pubTime)
		if age < minAge {
			violations = append(violations, ageViolation{
				ID:          pm.ID,
				Ecosystem:   pm.Ecosystem,
				Name:        pm.Name,
				Version:     pm.Version,
				PublishedAt: pm.Meta.PublishedAt,
				Age:         age,
			})
		}
	}
	return violations
}

// enforceMinReleaseAge enforces the project's minimum release age policy (default 5d)
// over every direct and transitive package in the resolved graph before updating nixpm.lock.
func enforceMinReleaseAge(
	pkgs []*nix.PkgManifest,
	sec manifest.SecurityConfig,
	cliMinAge string,
	ignoreMinAge bool,
	now time.Time,
) error {
	minAge, policyLabel, err := sec.EffectiveMinReleaseAge(cliMinAge, ignoreMinAge)
	if err != nil {
		return fmt.Errorf("[security].min_release_age: %w", err)
	}
	violations := findMinReleaseAgeViolations(pkgs, sec, minAge, now)
	if len(violations) == 0 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "minimum release age policy (%s) blocked %d package(s) published too recently:\n", policyLabel, len(violations))
	for _, v := range violations {
		pubStr := time.Unix(v.PublishedAt, 0).UTC().Format(time.RFC3339)
		fmt.Fprintf(&b, "  - %s (published %s, age %s < %s)\n", v.ID, pubStr, formatHumanAge(v.Age), policyLabel)
	}
	b.WriteString("Override for urgent CVE fixes via:\n")
	b.WriteString("  - CLI flag: nixpm install --ignore-min-age   (or --min-age 0)\n")
	b.WriteString("  - nixpm.toml [security]: min_release_age_exclude = [\"<eco>/<pkg>\"]  or  min_release_age = \"0\"")
	return fmt.Errorf("%s", b.String())
}
