package types

import (
	"net/url"

	"github.com/oszuidwest/zwfm-encoder/internal/validation"
)

// Webhook validation rule identifiers. Stored in validation.Issue.Code as
// stable rule identifiers; adapters in config/ and notify/ switch on these
// to map rules to context-specific messages.
const (
	// WebhookURLRequired means the webhook URL is empty.
	WebhookURLRequired = "url_required"
	// WebhookURLInvalid means the webhook URL is not a parseable request URI.
	WebhookURLInvalid = "url_invalid"
)

// ValidateWebhookURL reports webhook URL validation issues.
//
// A non-empty URL must parse as a request URI. An empty URL is accepted in
// AllowEmpty mode and rejected in RequireComplete mode.
func ValidateWebhookURL(rawURL string, mode validation.Mode) validation.Issues {
	if rawURL == "" {
		if mode == validation.RequireComplete {
			return validation.Issues{{Field: "url", Code: WebhookURLRequired}}
		}
		return nil
	}
	if _, err := url.ParseRequestURI(rawURL); err != nil {
		return validation.Issues{{Field: "url", Code: WebhookURLInvalid}}
	}
	return nil
}
