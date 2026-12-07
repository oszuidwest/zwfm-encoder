package types

import (
	"github.com/oszuidwest/zwfm-encoder/internal/validation"
	"slices"
	"testing"
)

func TestValidateWebhookURL(t *testing.T) {
	tests := []struct {
		name      string
		url       string
		mode      validation.Mode
		wantCodes []string
	}{
		{
			name:      "AllowEmpty accepts empty URL",
			url:       "",
			mode:      validation.AllowEmpty,
			wantCodes: nil,
		},
		{
			name:      "AllowEmpty accepts valid URL",
			url:       "https://hooks.example.com/silence",
			mode:      validation.AllowEmpty,
			wantCodes: nil,
		},
		{
			name:      "AllowEmpty rejects non-HTTP scheme",
			url:       "ftp://hooks.example.com/silence",
			mode:      validation.AllowEmpty,
			wantCodes: []string{WebhookURLInvalid},
		},
		{
			name:      "RequireComplete rejects empty URL",
			url:       "",
			mode:      validation.RequireComplete,
			wantCodes: []string{WebhookURLRequired},
		},
		{
			name:      "RequireComplete rejects unparseable URL",
			url:       "not a url",
			mode:      validation.RequireComplete,
			wantCodes: []string{WebhookURLInvalid},
		},
		{
			name:      "RequireComplete accepts valid URL",
			url:       "https://hooks.example.com/silence",
			mode:      validation.RequireComplete,
			wantCodes: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := issueCodes(ValidateWebhookURL(tt.url, tt.mode))
			if !slices.Equal(got, tt.wantCodes) {
				t.Fatalf("ValidateWebhookURL(%q, %v) codes = %v, want %v", tt.url, tt.mode, got, tt.wantCodes)
			}
		})
	}
}
