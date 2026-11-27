package main

import (
	"net/url"
	"strings"

	"github.com/keakon/chord/internal/tui/terminaltext"
)

func disclosureEndpoint(value string) string {
	if !strings.Contains(value, "://") {
		return truncateDisclosureTarget(value)
	}
	endpoint, err := url.Parse(value)
	if err != nil {
		return "(endpoint; contents hidden)"
	}
	endpoint.User = nil
	endpoint.RawQuery = ""
	endpoint.ForceQuery = false
	endpoint.Fragment = ""
	endpoint.RawFragment = ""
	return truncateDisclosureTarget(endpoint.String())
}

func projectTrustDisplayText(text string) string {
	text = terminaltext.Sanitize(text)
	return strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(text)
}
