package schemas

import (
	"testing"
)

// TestAWSSigV4ConfigValidate_SecretReferences: a region or session name from an
// env reference is checked as it resolves, and one that resolves to nothing says
// which reference to set.
func TestAWSSigV4ConfigValidate_SecretReferences(t *testing.T) {
	t.Setenv("SIGV4_TEST_REGION", "us-gov-west-1")
	t.Setenv("SIGV4_TEST_SESSION", "bifrost-gov")
	t.Setenv("SIGV4_TEST_BAD_REGION", "US West")
	t.Setenv("SIGV4_TEST_ROLE", "arn:aws:iam::123456789012:role/from-env")
	t.Setenv("SIGV4_TEST_BAD_ROLE", "gateway")
	role := NewSecretVar("arn:aws-us-gov:iam::123456789012:role/gateway")
	ok := &AWSSigV4Config{Region: NewSecretVar("env.SIGV4_TEST_REGION"), RoleARN: role, SessionName: NewSecretVar("env.SIGV4_TEST_SESSION")}
	if err := ok.Validate(); err != nil {
		t.Fatalf("resolved references: %v", err)
	}
	if got := ok.Region.GetValue(); got != "us-gov-west-1" {
		t.Fatalf("region resolved to %q", got)
	}
	if err := (&AWSSigV4Config{Region: NewSecretVar("us-east-1"), RoleARN: NewSecretVar("env.SIGV4_TEST_ROLE")}).Validate(); err != nil {
		t.Fatalf("a role from env: %v", err)
	}
	for name, tc := range map[string]struct {
		cfg  *AWSSigV4Config
		want string
	}{
		"unset env":                {&AWSSigV4Config{Region: NewSecretVar("env.SIGV4_TEST_UNSET_REGION")}, "aws_sigv4.region references env.SIGV4_TEST_UNSET_REGION, which does not resolve to an AWS region"},
		"env holding a non-region": {&AWSSigV4Config{Region: NewSecretVar("env.SIGV4_TEST_BAD_REGION")}, "aws_sigv4.region references env.SIGV4_TEST_BAD_REGION, which does not resolve to an AWS region"},
		"missing region":           {&AWSSigV4Config{}, "aws_sigv4.region must be an AWS region such as us-east-1"},
		// An unresolved role would otherwise sign as Bifrost's own identity.
		"unset env role":        {&AWSSigV4Config{Region: NewSecretVar("us-east-1"), RoleARN: NewSecretVar("env.SIGV4_TEST_UNSET_ROLE")}, "aws_sigv4.role_arn references env.SIGV4_TEST_UNSET_ROLE, which does not resolve to an IAM role ARN"},
		"env holding a non-ARN": {&AWSSigV4Config{Region: NewSecretVar("us-east-1"), RoleARN: NewSecretVar("env.SIGV4_TEST_BAD_ROLE")}, "aws_sigv4.role_arn references env.SIGV4_TEST_BAD_ROLE, which does not resolve to an IAM role ARN"},
	} {
		if err := tc.cfg.Validate(); err == nil || err.Error() != tc.want {
			t.Errorf("%s: expected %q, got %v", name, tc.want, err)
		}
	}
}

func TestAWSSigV4ConfigValidate(t *testing.T) {
	valid := func() *AWSSigV4Config {
		return &AWSSigV4Config{Region: NewSecretVar("us-gov-west-1")}
	}
	if err := valid().Validate(); err != nil {
		t.Fatalf("region only: %v", err)
	}
	for name, cfg := range map[string]*AWSSigV4Config{
		"every allowed service": {Region: NewSecretVar("us-east-1"), Service: "execute-api"},
		"aws-mcp":               {Region: NewSecretVar("eu-central-1"), Service: "aws-mcp"},
		"lambda":                {Region: NewSecretVar("ap-southeast-2"), Service: "lambda"},
		"role with all options": {Region: NewSecretVar("us-east-1"), RoleARN: NewSecretVar("arn:aws:iam::123456789012:role/path/gateway"), ExternalID: NewSecretVar("ext"), SessionName: NewSecretVar("bifrost@mcp")},
		"govcloud role":         {Region: NewSecretVar("us-gov-west-1"), RoleARN: NewSecretVar("arn:aws-us-gov:iam::123456789012:role/gateway")},
		"role from env":         {Region: NewSecretVar("us-east-1"), RoleARN: &SecretVar{Val: "", SecretType: SecretTypeEnv}},
	} {
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, tc := range map[string]struct {
		mutate func(*AWSSigV4Config)
		want   string
	}{
		"no region":                  {func(c *AWSSigV4Config) { c.Region = NewSecretVar("") }, "aws_sigv4.region must be an AWS region such as us-east-1"},
		"malformed region":           {func(c *AWSSigV4Config) { c.Region = NewSecretVar("us east 1") }, "aws_sigv4.region must be an AWS region such as us-east-1"},
		"service outside allowlist":  {func(c *AWSSigV4Config) { c.Service = "s3" }, "aws_sigv4.service must be one of bedrock-agentcore, aws-mcp, lambda, execute-api"},
		"secretsmanager":             {func(c *AWSSigV4Config) { c.Service = "secretsmanager" }, "aws_sigv4.service must be one of bedrock-agentcore, aws-mcp, lambda, execute-api"},
		"user ARN instead of a role": {func(c *AWSSigV4Config) { c.RoleARN = NewSecretVar("arn:aws:iam::123456789012:user/alice") }, "aws_sigv4.role_arn must be an IAM role ARN such as arn:aws:iam::123456789012:role/name"},
		"short account id":           {func(c *AWSSigV4Config) { c.RoleARN = NewSecretVar("arn:aws:iam::1234:role/r") }, "aws_sigv4.role_arn must be an IAM role ARN such as arn:aws:iam::123456789012:role/name"},
		"external id without role":   {func(c *AWSSigV4Config) { c.ExternalID = NewSecretVar("ext") }, "aws_sigv4.external_id requires role_arn"},
		"session name without role":  {func(c *AWSSigV4Config) { c.SessionName = NewSecretVar("mcp") }, "aws_sigv4.session_name requires role_arn"},
		"session name with a space": {func(c *AWSSigV4Config) {
			c.RoleARN = NewSecretVar("arn:aws:iam::123456789012:role/r")
			c.SessionName = NewSecretVar("two words")
		}, "aws_sigv4.session_name must be 2 to 64 letters, digits or +=,.@_- characters"},
		"session name of one char": {func(c *AWSSigV4Config) {
			c.RoleARN = NewSecretVar("arn:aws:iam::123456789012:role/r")
			c.SessionName = NewSecretVar("a")
		}, "aws_sigv4.session_name must be 2 to 64 letters, digits or +=,.@_- characters"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := valid()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil || err.Error() != tc.want {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
	if err := (*AWSSigV4Config)(nil).Validate(); err == nil || err.Error() != "aws_sigv4 is required for aws_sigv4 auth type" {
		t.Fatalf("expected an error for a missing block, got %v", err)
	}
}

func TestAWSSigV4ConfigEqualAndService(t *testing.T) {
	base := &AWSSigV4Config{Region: NewSecretVar("us-east-1"), RoleARN: NewSecretVar("arn:aws:iam::123456789012:role/r")}
	if got := base.SigningService(); got != DefaultAWSSigV4Service {
		t.Fatalf("empty service signs as %q, want %q", got, DefaultAWSSigV4Service)
	}
	explicitDefault := *base
	explicitDefault.Service = DefaultAWSSigV4Service
	if !base.Equal(&explicitDefault) {
		t.Fatal("an empty service and the default one are the same setting")
	}
	for name, mutate := range map[string]func(*AWSSigV4Config){
		"region":          func(c *AWSSigV4Config) { c.Region = NewSecretVar("us-west-2") },
		"service":         func(c *AWSSigV4Config) { c.Service = "lambda" },
		"role":            func(c *AWSSigV4Config) { c.RoleARN = NewSecretVar("arn:aws:iam::123456789012:role/other") },
		"external id":     func(c *AWSSigV4Config) { c.ExternalID = NewSecretVar("ext") },
		"session name":    func(c *AWSSigV4Config) { c.SessionName = NewSecretVar("mcp") },
		"region from env": func(c *AWSSigV4Config) { c.Region = NewSecretVar("env.SIGV4_EQUAL_REGION") },
	} {
		changed := *base
		mutate(&changed)
		if base.Equal(&changed) {
			t.Errorf("a different %s must not compare equal", name)
		}
	}
	if !(*AWSSigV4Config)(nil).Equal(nil) || base.Equal(nil) {
		t.Fatal("nil compares equal only to nil")
	}
}

// TestAWSSigV4ConfigRedaction: a read shows literal identifiers, masks the external
// ID and any secret reference; an update that sends the mask back keeps the stored reference.
func TestAWSSigV4ConfigRedaction(t *testing.T) {
	t.Setenv("SIGV4_SCHEMA_ROLE", "arn:aws:iam::123456789012:role/from-env")
	t.Setenv("SIGV4_SCHEMA_REGION", "us-gov-west-1")
	stored := &AWSSigV4Config{Region: NewSecretVar("env.SIGV4_SCHEMA_REGION"), RoleARN: NewSecretVar("env.SIGV4_SCHEMA_ROLE"), ExternalID: NewSecretVar("literal-ext"), SessionName: NewSecretVar("bifrost")}
	redacted := stored.Redacted()
	if redacted.Region.GetValue() == "us-gov-west-1" || !redacted.Region.IsFromEnv() {
		t.Fatalf("a region from env must be masked and keep its reference, got %+v", redacted.Region)
	}
	if redacted.SessionName.GetValue() != "bifrost" {
		t.Fatalf("a literal session name reads back as set, got %q", redacted.SessionName.GetValue())
	}
	if redacted.RoleARN.GetValue() == "arn:aws:iam::123456789012:role/from-env" || !redacted.RoleARN.IsFromEnv() {
		t.Fatalf("a role ARN from env must be masked and keep its reference, got %+v", redacted.RoleARN)
	}
	if redacted.ExternalID.GetValue() == "literal-ext" || !redacted.ExternalID.IsMaskedPlaceholder() {
		t.Fatalf("a literal external ID must be masked, got %q", redacted.ExternalID.GetValue())
	}
	if stored.RoleARN.GetValue() != "arn:aws:iam::123456789012:role/from-env" {
		t.Fatal("redaction must not mutate the stored block")
	}

	// A client that sends back only the masked text it read.
	update := &AWSSigV4Config{Region: NewSecretVar(redacted.Region.GetValue()), RoleARN: NewSecretVar(redacted.RoleARN.GetValue()), ExternalID: NewSecretVar("new-ext")}
	update.KeepMaskedFrom(stored)
	if !update.Region.IsFromEnv() || update.Region.GetValue() != "us-gov-west-1" {
		t.Fatalf("a masked region keeps the stored reference, got %+v", update.Region)
	}
	if !update.RoleARN.IsFromEnv() || update.RoleARN.GetValue() != "arn:aws:iam::123456789012:role/from-env" {
		t.Fatalf("a masked role ARN keeps the stored reference, got %+v", update.RoleARN)
	}
	if update.ExternalID.GetValue() != "new-ext" {
		t.Fatal("a value that was sent replaces the stored one")
	}
	resent := &AWSSigV4Config{ExternalID: NewSecretVar(redacted.ExternalID.GetValue())}
	resent.KeepMaskedFrom(stored)
	if resent.ExternalID.GetValue() != "literal-ext" {
		t.Fatalf("a masked external ID keeps the stored value, got %q", resent.ExternalID.GetValue())
	}
	if (*AWSSigV4Config)(nil).Redacted() != nil {
		t.Fatal("a nil block redacts to nil")
	}
	update.KeepMaskedFrom(nil)
}

func TestCheckAWSSigV4Headers(t *testing.T) {
	if err := CheckAWSSigV4Headers(map[string]SecretVar{"X-Api-Version": *NewSecretVar("2")}, WhiteList{"x-tenant-id", "*"}); err != nil {
		t.Fatalf("ordinary headers are allowed: %v", err)
	}
	if err := CheckAWSSigV4Headers(map[string]SecretVar{"x-amz-date": *NewSecretVar("now")}, nil); err == nil {
		t.Fatal("a configured x-amz-* header must be refused")
	}
	if err := CheckAWSSigV4Headers(nil, WhiteList{"AUTHORIZATION"}); err == nil {
		t.Fatal("forwarding Authorization must be refused")
	}
}

func TestIsAWSSigV4ReservedHeader(t *testing.T) {
	for name, want := range map[string]bool{
		"Authorization":          true,
		"authorization":          true,
		"X-Amz-Date":             true,
		"x-amz-security-token":   true,
		"X-Amz-Target":           true,
		" X-Amz-Content-Sha256 ": true,
		"X-Amzn-Trace-Id":        false,
		"X-Api-Key":              false,
		"Mcp-Session-Id":         false,
	} {
		if got := IsAWSSigV4ReservedHeader(name); got != want {
			t.Errorf("IsAWSSigV4ReservedHeader(%q) = %v, want %v", name, got, want)
		}
	}
}
