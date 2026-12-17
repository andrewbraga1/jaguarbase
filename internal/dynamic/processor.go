package dynamic

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/andrewbraga1/jaguarbase/internal/config"
)

var (
	cpfRegex           = regexp.MustCompile(`\b\d{3}\.?\d{3}\.?\d{3}-?\d{2}\b`)
	cnpjRegex          = regexp.MustCompile(`\b\d{2}\.?\d{3}\.?\d{3}/?\d{4}-?\d{2}\b`)
	awsKeyRegex        = regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}\b`)
	jwtTokenRegex      = regexp.MustCompile(`\beyJ[a-zA-Z0-9_-]{5,}\.eyJ[a-zA-Z0-9_-]{5,}\.[a-zA-Z0-9_-]{5,}\b`)
	apiSecretTokenRgx  = regexp.MustCompile(`\b(?:sk-[a-zA-Z0-9_-]{12,}|gh[pousr]_[a-zA-Z0-9]{16,}|github_pat_[a-zA-Z0-9_]{20,}|xox[baprs]-[a-zA-Z0-9-]{10,}|glpat-[a-zA-Z0-9_-]{16,})\b`)
	bearerTokenRegex   = regexp.MustCompile(`(?i)\bbearer\s+[a-zA-Z0-9._\-+/=]{12,}`)
	labeledSecretRegex = regexp.MustCompile(`(?i)\b(aws_secret_access_key|api[_-]?key|secret[_-]?key|access[_-]?token|auth[_-]?token)\s*([:=])\s*["']?[a-zA-Z0-9/+=._-]{12,}["']?`)
	emailRegex         = regexp.MustCompile(`\b[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}\b`)
	creditCardRegex    = regexp.MustCompile(`\b(?:\d{4}[-\s]?){3}\d{4}\b`)
	phoneRegex         = regexp.MustCompile(`\b(?:\+?55\s?)?(?:\(?\d{2}\)?\s?)?(?:9\s?\d{4}[-\s]?\d{4}|\d{4}[-\s]?\d{4})\b`)
)

// SanitizeEntitiesInText scans arbitrary free-text and redacts sensitive PII entities and high-entropy secrets
// (CPF, CNPJ, AWS keys, JWT/API/Bearer tokens, email, phone, credit card)
// ensuring sensitive entities never reach external embedders or LLMs unmasked (JB-05 & FRONT-2).
func SanitizeEntitiesInText(text string) string {
	if text == "" {
		return text
	}
	text = cnpjRegex.ReplaceAllString(text, "[CNPJ_REDACTED]")
	text = cpfRegex.ReplaceAllString(text, "[CPF_REDACTED]")
	text = awsKeyRegex.ReplaceAllString(text, "[AWS_KEY_REDACTED]")
	text = jwtTokenRegex.ReplaceAllString(text, "[TOKEN_REDACTED]")
	text = apiSecretTokenRgx.ReplaceAllString(text, "[TOKEN_REDACTED]")
	text = bearerTokenRegex.ReplaceAllString(text, "Bearer [TOKEN_REDACTED]")
	text = labeledSecretRegex.ReplaceAllString(text, "${1}${2}[SECRET_REDACTED]")
	text = emailRegex.ReplaceAllString(text, "[EMAIL_REDACTED]")
	text = creditCardRegex.ReplaceAllString(text, "[CARD_REDACTED]")
	text = phoneRegex.ReplaceAllString(text, "[PHONE_REDACTED]")
	return text
}

// VaultProvider defines the contract for any PII tokenization backend (e.g., Redis).
type VaultProvider interface {
	Tokenize(ctx context.Context, columnName string, raw string) (string, error)
}

// ScannerProvider defines the contract for prompt injection detection (e.g., RE2 Scanner).
type ScannerProvider interface {
	CheckTaint(payload string) bool
}

// Processor applies manifestation rules dynamically to raw database rows.
type Processor struct {
	vault   VaultProvider
	scanner ScannerProvider
}

// NewProcessor initializes the dynamic rule engine.
func NewProcessor(v VaultProvider, s ScannerProvider) *Processor {
	return &Processor{
		vault:   v,
		scanner: s,
	}
}

// ProcessRow takes a raw row (map) and applies the schema's governance rules.
// It enforces Fail-Closed mechanics: if a rule is unknown or tokenization fails, it aborts.
func (p *Processor) ProcessRow(ctx context.Context, row map[string]any, schema []config.ColumnDef) (map[string]any, error) {
	// Pre-allocate map capacity to reduce GC pressure
	safeRow := make(map[string]any, len(row)+1)
	isTainted := false

	for _, colDef := range schema {
		val, exists := row[colDef.Column]
		if !exists || val == nil {
			safeRow[colDef.Column] = nil
			continue
		}

		switch colDef.Governance {
		case "pii_vault":
			var strVal string
			switch v := val.(type) {
			case string:
				strVal = v
			case []byte:
				strVal = string(v)
			default:
				return nil, fmt.Errorf("Fail-Closed: pii_vault requires string or byte slice for column '%s', got %T", colDef.Column, val)
			}

			token, err := p.vault.Tokenize(ctx, colDef.Column, strVal)
			if err != nil {
				return nil, fmt.Errorf("failed to tokenize column '%s': %w", colDef.Column, err)
			}
			safeRow[colDef.Column] = token

		case "untrusted_input":
			var payload string
			switch v := val.(type) {
			case string:
				payload = v
			case []byte:
				payload = string(v)
			case map[string]any, []any:
				jsonBytes, err := json.Marshal(v)
				if err != nil {
					return nil, fmt.Errorf("Fail-Closed: failed to serialize structured untrusted_input in column '%s': %w", colDef.Column, err)
				}
				payload = string(jsonBytes)
			default:
				payload = fmt.Sprintf("%v", v)
			}

			if p.scanner.CheckTaint(payload) {
				isTainted = true
			}
			safeRow[colDef.Column] = val // Keep original, but flag the entire row as tainted

		case "pii_mask":
			var strVal string
			switch v := val.(type) {
			case string:
				strVal = v
			case []byte:
				strVal = string(v)
			default:
				strVal = fmt.Sprintf("%v", v)
			}
			if p.scanner != nil && p.scanner.CheckTaint(strVal) {
				isTainted = true
			}
			safeRow[colDef.Column] = SanitizeEntitiesInText(strVal)

		case "none", "":
			if p.scanner != nil {
				if strVal, ok := val.(string); ok && p.scanner.CheckTaint(strVal) {
					isTainted = true
				}
			}
			safeRow[colDef.Column] = val

		default:
			// Fail-closed on unrecognized governance directives
			return nil, fmt.Errorf("Fail-Closed: unknown governance rule '%s' for column '%s'", colDef.Governance, colDef.Column)
		}
	}

	// Append the system-level taint flag for the Execution Engine
	safeRow["_is_tainted"] = isTainted

	return safeRow, nil
}
