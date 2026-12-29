package schemas

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// DefaultAWSSigV4Service is the SigV4 signing name of Amazon Bedrock AgentCore, used
// when an aws_sigv4 block names no service.
const DefaultAWSSigV4Service = "bedrock-agentcore"

// AllowedAWSSigV4Services are the signing names an aws_sigv4 upstream may be signed for:
// the AWS services that host MCP servers, agents or HTTP APIs. Any other service would
// let whoever registers an upstream call that AWS API as Bifrost's own identity.
var AllowedAWSSigV4Services = []string{DefaultAWSSigV4Service, "aws-mcp", "lambda", "execute-api"}

var (
	awsRegionPattern      = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	awsRoleARNPattern     = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/[\w+=,.@/-]+$`)
	awsSessionNamePattern = regexp.MustCompile(`^[\w+=,.@-]{2,64}$`)
)

// AWSSigV4Config configures aws_sigv4 authentication of an upstream MCP server or
// agent: Bifrost signs every request with SigV4, using the AWS identity it runs as
// (environment, Pod Identity, IRSA, instance profile), optionally assuming RoleARN first.
type AWSSigV4Config struct {
	Region      *SecretVar `json:"region"`                 // signing region, required
	Service     string     `json:"service,omitempty"`      // signing name; empty: bedrock-agentcore
	RoleARN     *SecretVar `json:"role_arn,omitempty"`     // role to assume before signing
	ExternalID  *SecretVar `json:"external_id,omitempty"`  // sts:ExternalId of the AssumeRole call
	SessionName *SecretVar `json:"session_name,omitempty"` // role session name; empty: bifrost-session
}

// Deprecated: use AWSSigV4Config.
type MCPAWSSigV4Config = AWSSigV4Config

// SigningService returns the service requests are signed for.
func (c *AWSSigV4Config) SigningService() string {
	if service := strings.TrimSpace(c.Service); service != "" {
		return service
	}
	return DefaultAWSSigV4Service
}

// Validate checks the block without network access. A value held in a secret reference
// is checked as it resolves.
func (c *AWSSigV4Config) Validate() error {
	if c == nil {
		return fmt.Errorf("aws_sigv4 is required for aws_sigv4 auth type")
	}
	if !awsRegionPattern.MatchString(strings.TrimSpace(c.Region.GetValue())) {
		if c.Region.IsFromSecret() {
			return fmt.Errorf("aws_sigv4.region references %s, which does not resolve to an AWS region", c.Region.GetRawRef())
		}
		return fmt.Errorf("aws_sigv4.region must be an AWS region such as us-east-1")
	}
	if !slices.Contains(AllowedAWSSigV4Services, c.SigningService()) {
		return fmt.Errorf("aws_sigv4.service must be one of %s", strings.Join(AllowedAWSSigV4Services, ", "))
	}
	hasRole := c.RoleARN.IsSet()
	if hasRole && !awsRoleARNPattern.MatchString(strings.TrimSpace(c.RoleARN.GetValue())) {
		if c.RoleARN.IsFromSecret() {
			return fmt.Errorf("aws_sigv4.role_arn references %s, which does not resolve to an IAM role ARN", c.RoleARN.GetRawRef())
		}
		return fmt.Errorf("aws_sigv4.role_arn must be an IAM role ARN such as arn:aws:iam::123456789012:role/name")
	}
	if c.ExternalID.IsSet() && !hasRole {
		return fmt.Errorf("aws_sigv4.external_id requires role_arn")
	}
	if c.SessionName.IsSet() {
		if !hasRole {
			return fmt.Errorf("aws_sigv4.session_name requires role_arn")
		}
		if !awsSessionNamePattern.MatchString(strings.TrimSpace(c.SessionName.GetValue())) {
			return fmt.Errorf("aws_sigv4.session_name must be 2 to 64 letters, digits or +=,.@_- characters")
		}
	}
	return nil
}

// Equal reports whether c and o hold the same settings.
func (c *AWSSigV4Config) Equal(o *AWSSigV4Config) bool {
	if c == nil || o == nil {
		return c == o
	}
	return c.Region.Equals(o.Region) && c.SigningService() == o.SigningService() && c.RoleARN.Equals(o.RoleARN) &&
		c.ExternalID.Equals(o.ExternalID) && c.SessionName.Equals(o.SessionName)
}

// Redacted returns a copy for an API response. The external ID is always masked; the
// other fields are identifiers and read back as set unless held in an env or vault
// reference.
func (c *AWSSigV4Config) Redacted() *AWSSigV4Config {
	if c == nil {
		return nil
	}
	cfg := *c
	cfg.Region = c.Region.RedactedIfSecret()
	cfg.RoleARN = c.RoleARN.RedactedIfSecret()
	cfg.ExternalID = c.ExternalID.Redacted()
	cfg.SessionName = c.SessionName.RedactedIfSecret()
	return &cfg
}

// KeepMaskedFrom replaces each masked value in c with existing's stored one, so an
// update that sends back what a read returned keeps the stored references.
func (c *AWSSigV4Config) KeepMaskedFrom(existing *AWSSigV4Config) {
	if c == nil || existing == nil {
		return
	}
	if c.Region.IsMaskedPlaceholder() {
		c.Region = existing.Region
	}
	if c.RoleARN.IsMaskedPlaceholder() {
		c.RoleARN = existing.RoleARN
	}
	if c.ExternalID.IsMaskedPlaceholder() {
		c.ExternalID = existing.ExternalID
	}
	if c.SessionName.IsMaskedPlaceholder() {
		c.SessionName = existing.SessionName
	}
}

// CheckAWSSigV4Headers refuses a configured header, or a header callers may
// forward, that the SigV4 signer sets on an aws_sigv4 client.
func CheckAWSSigV4Headers(headers map[string]SecretVar, allowedExtraHeaders WhiteList) error {
	for name := range headers {
		if IsAWSSigV4ReservedHeader(name) {
			return fmt.Errorf("header %q is set by the SigV4 signer and cannot be configured", name)
		}
	}
	for _, name := range allowedExtraHeaders {
		if IsAWSSigV4ReservedHeader(name) {
			return fmt.Errorf("allowed_extra_headers cannot include %q: it is set by the SigV4 signer", name)
		}
	}
	return nil
}

// IsAWSSigV4ReservedHeader reports whether a header is set by the SigV4 signer, so an
// aws_sigv4 client may neither configure it nor accept it from a caller.
func IsAWSSigV4ReservedHeader(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == "authorization" || strings.HasPrefix(lower, "x-amz-")
}
