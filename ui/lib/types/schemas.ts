import { validatePatternAlias } from "@/components/modelAccess/utils";
import { KnownProvidersNames } from "@/lib/constants/logs";
import { MCP_AWS_SIGV4_SERVICES, MCP_MAX_PROTOCOL_VERSIONS } from "@/lib/constants/mcp";
import i18n from "@/lib/i18n";
import { msg } from "@/lib/i18n/validationMessage";
import { JOB_ID_PLACEHOLDER } from "@/lib/types/relays";
import { isRedacted } from "@/lib/utils/validation";
import { z } from "zod";

// Global error map - turns Zod's default messages into readable, human-friendly ones.
// Individual schemas can still override by passing their own message.
z.config({
	customError: (issue) => {
		if (issue.code === "invalid_type") {
			// Field is missing / undefined
			if (issue.input === undefined || issue.input === null) {
				return i18n.t("validation.fieldRequired");
			}
			const expected = issue.expected;
			const received = typeof issue.input;
			if (expected === "number") return i18n.t("validation.validNumber");
			if (expected === "string") return i18n.t("validation.validText");
			if (expected === "boolean") return i18n.t("validation.trueOrFalse");
			return i18n.t("validation.expectedReceived", { expected, received });
		}
		if (issue.code === "too_small") {
			if (issue.origin === "string" && issue.minimum === 1) {
				return i18n.t("validation.fieldRequired");
			}
			if (issue.origin === "number") {
				return i18n.t("validation.minNumber", { minimum: String(issue.minimum) });
			}
			if (issue.origin === "array" && issue.minimum === 1) {
				return i18n.t("validation.atLeastOneItem");
			}
		}
		if (issue.code === "too_big") {
			if (issue.origin === "number") {
				return i18n.t("validation.maxNumber", { maximum: String(issue.maximum) });
			}
			if (issue.origin === "string") {
				return i18n.t("validation.maxChars", { maximum: String(issue.maximum) });
			}
		}
		if (issue.code === "invalid_format") {
			if (issue.format === "url") return i18n.t("validation.validUrl");
			if (issue.format === "email") return i18n.t("validation.validEmail");
		}
		return undefined; // fall back to Zod default
	},
});

// Base Zod schemas matching the TypeScript types

// Known provider schema
export const knownProviderSchema = z.enum(KnownProvidersNames as unknown as [string, ...string[]]);

// Custom provider name schema (branded type simulation)
export const customProviderNameSchema = z.string().min(1, msg("validation.customProviderNameIsRequired"));

// Model provider name schema (union of known and custom providers)
export const modelProviderNameSchema = z.union([knownProviderSchema, customProviderNameSchema]);

// SecretVar schema - matches the Go SecretVar type from schemas/secretvar.go
export const _secretVarBase = z.object({
	value: z.string().optional(),
	ref: z.string().optional(),
	type: z.enum(["plain_text", "env", "vault"]).optional(),
});

// Extending the base schema
export const secretVarSchema = Object.assign(_secretVarBase, {
	required: (message: string) => _secretVarBase.refine((v) => !!v?.value?.trim() || !!v?.ref?.trim(), message),
});

// Helper to check if a secretVar field has a value or secret reference
export function isSecretVarSet(v: { value?: string; ref?: string } | undefined): boolean {
	if (!v) return false;
	return !!v.value?.trim() || !!v.ref?.trim();
}

// Message for private_key_jwt settings saved without the key they configure.
export const privateKeyRequiredMessage = () => i18n.t("validation.mcp.privateKeyRequired");

// Message for a send method chosen without the secret it sends.
export const secretRequiredForMethodMessage = () => i18n.t("validation.mcp.secretRequiredForMethod");

// UpstreamClientAuthValues is how Bifrost authenticates at an upstream token endpoint: a client
// secret, or a private key signing a client assertion. Mirrors the server's UpstreamClientAuth.
export interface UpstreamClientAuthValues {
	authMode?: string;
	secret?: { value?: string; ref?: string };
	method?: string;
	key?: { value?: string; ref?: string };
	keyId?: string;
	alg?: string;
	audience?: string;
}

// idjagUpstreamAuth returns a token_exchange block's id_jag upstream authentication, or undefined
// for the direct profile, whose hidden fields must not be checked.
export function idjagUpstreamAuth(te?: {
	profile?: string;
	resource_auth_mode?: string;
	resource_client_secret?: { value?: string; ref?: string };
	resource_client_auth_method?: string;
	resource_private_key?: { value?: string; ref?: string };
	resource_key_id?: string;
	resource_signing_algorithm?: string;
	resource_assertion_audience?: string;
}): UpstreamClientAuthValues | undefined {
	if (te?.profile !== "id_jag") return undefined;
	return {
		authMode: te.resource_auth_mode,
		secret: te.resource_client_secret,
		method: te.resource_client_auth_method,
		key: te.resource_private_key,
		keyId: te.resource_key_id,
		alg: te.resource_signing_algorithm,
		audience: te.resource_assertion_audience,
	};
}

// hasPrivateKeySettingsWithoutKey reports authentication set to private_key_jwt, or carrying a key
// ID, signing algorithm or assertion audience, without a private key. Saved as is, the payload would
// drop the key settings, so the forms refuse it.
export function hasPrivateKeySettingsWithoutKey(a?: UpstreamClientAuthValues): boolean {
	if (!a || isSecretVarSet(a.key)) return false;
	return a.authMode === "private_key" || !!(a.keyId?.trim() || a.alg || a.audience?.trim());
}

// hasSendMethodWithoutSecret reports authentication that names how to send the client secret but
// has none. The payload would drop the method, which the server refuses.
export function hasSendMethodWithoutSecret(a?: UpstreamClientAuthValues): boolean {
	return !!a?.method && !isSecretVarSet(a.secret);
}

// The client_credentials fields clientCredentialsIssues checks.
interface ClientCredentialsFields {
	token_url?: string;
	client_id?: { value?: string; ref?: string };
	client_secret?: { value?: string; ref?: string };
	auth_method?: string;
	private_key?: { value?: string; ref?: string };
	key_id?: string;
	signing_algorithm?: string;
	assertion_audience?: string;
	auth_mode?: string;
}

// clientCredentialsIssues mirrors the server's check of a client_credentials block: a client ID, a
// secret or a private key but not both, key settings only with a key, and https URLs. The create
// form and the edit sheet both report these beside the field they name.
export function clientCredentialsIssues(cc?: ClientCredentialsFields): { path: keyof ClientCredentialsFields; message: string }[] {
	const issues: { path: keyof ClientCredentialsFields; message: string }[] = [];
	const auth: UpstreamClientAuthValues = {
		authMode: cc?.auth_mode,
		secret: cc?.client_secret,
		method: cc?.auth_method,
		key: cc?.private_key,
		keyId: cc?.key_id,
		alg: cc?.signing_algorithm,
		audience: cc?.assertion_audience,
	};
	if (!isSecretVarSet(cc?.client_id)) {
		issues.push({ path: "client_id", message: i18n.t("registry.clientCredentials.clientIdRequired", { ns: "mcp" }) });
	}
	if (isSecretVarSet(auth.secret) && isSecretVarSet(auth.key)) {
		issues.push({ path: "private_key", message: i18n.t("registry.form.resourceBothAuth", { ns: "mcp" }) });
	} else if (hasPrivateKeySettingsWithoutKey(auth)) {
		issues.push({ path: "private_key", message: privateKeyRequiredMessage() });
	} else if (!isSecretVarSet(auth.secret) && !isSecretVarSet(auth.key)) {
		issues.push({ path: "client_secret", message: i18n.t("registry.clientCredentials.secretRequired", { ns: "mcp" }) });
	}
	if (hasSendMethodWithoutSecret(auth)) {
		issues.push({ path: "client_secret", message: secretRequiredForMethodMessage() });
	}
	if (cc?.token_url?.trim() && !isHTTPSOrLoopbackURL(cc.token_url.trim())) {
		issues.push({ path: "token_url", message: i18n.t("registry.form.resourceTokenEndpointHttps", { ns: "mcp" }) });
	}
	if (auth.audience?.trim() && !isHTTPSOrLoopbackURL(auth.audience.trim())) {
		issues.push({ path: "assertion_audience", message: i18n.t("registry.form.assertionAudienceHttps", { ns: "mcp" }) });
	}
	return issues;
}

// The aws_sigv4 fields awsSigV4Issues checks.
interface AWSSigV4Fields {
	region?: { value?: string; ref?: string };
	service?: string;
	role_arn?: { value?: string; ref?: string };
	external_id?: { value?: string; ref?: string };
	session_name?: { value?: string; ref?: string };
}

const awsRegionPattern = /^[a-z]{2}(-[a-z]+)+-[0-9]+$/;
const awsRoleARNPattern = /^arn:aws[a-z-]*:iam::[0-9]{12}:role\/[\w+=,.@/-]+$/;
const awsSessionNamePattern = /^[\w+=,.@-]{2,64}$/;

// A literal value to check against a pattern; a secret reference is checked by the server as it resolves.
const literalOf = (v?: { value?: string; ref?: string }) => (v?.ref?.trim() ? undefined : v?.value?.trim());

// awsSigV4Issues mirrors the server's check of an aws_sigv4 block: a region, a role ARN, and an
// external ID or session name only with a role. Patterns apply to literals only.
export function awsSigV4Issues(cfg?: AWSSigV4Fields): { path: keyof AWSSigV4Fields; message: string }[] {
	const issues: { path: keyof AWSSigV4Fields; message: string }[] = [];
	const region = literalOf(cfg?.region);
	if (!isSecretVarSet(cfg?.region)) {
		issues.push({ path: "region", message: i18n.t("registry.awsSigV4.regionRequired", { ns: "mcp" }) });
	} else if (region && !awsRegionPattern.test(region)) {
		issues.push({ path: "region", message: i18n.t("registry.awsSigV4.regionInvalid", { ns: "mcp" }) });
	}
	const role = literalOf(cfg?.role_arn);
	if (role && !awsRoleARNPattern.test(role)) {
		issues.push({ path: "role_arn", message: i18n.t("registry.awsSigV4.roleArnInvalid", { ns: "mcp" }) });
	}
	const hasRole = isSecretVarSet(cfg?.role_arn);
	if (isSecretVarSet(cfg?.external_id) && !hasRole) {
		issues.push({ path: "external_id", message: i18n.t("registry.awsSigV4.needsRole", { ns: "mcp" }) });
	}
	const session = literalOf(cfg?.session_name);
	if (isSecretVarSet(cfg?.session_name) && !hasRole) {
		issues.push({ path: "session_name", message: i18n.t("registry.awsSigV4.needsRole", { ns: "mcp" }) });
	} else if (session && !awsSessionNamePattern.test(session)) {
		issues.push({ path: "session_name", message: i18n.t("registry.awsSigV4.sessionNameInvalid", { ns: "mcp" }) });
	}
	return issues;
}

// awsSigV4ReservedHeader returns the first configured or forwardable header the SigV4 signer sets
// (Authorization or X-Amz-*), which the server refuses on an aws_sigv4 client.
export function awsSigV4ReservedHeader(headers?: Record<string, unknown>, allowedExtraHeaders?: string[]): string | undefined {
	const reserved = (name: string) => {
		const lower = name.trim().toLowerCase();
		return lower === "authorization" || lower.startsWith("x-amz-");
	};
	return [...Object.keys(headers ?? {}), ...(allowedExtraHeaders ?? [])].find(reserved);
}

// Azure key config schema
export const azureKeyConfigSchema = z
	.object({
		_auth_type: z.enum(["api_key", "entra_id", "default_credential"]).optional(),
		endpoint: secretVarSchema.optional(),
		client_id: secretVarSchema.optional(),
		client_secret: secretVarSchema.optional(),
		tenant_id: secretVarSchema.optional(),
		scopes: z.array(z.string()).optional(),
		use_speech_endpoints: z.boolean().optional(),
		use_voice_live_endpoints: z.boolean().optional(),
	})
	.refine((data) => isSecretVarSet(data.endpoint), {
		error: () => i18n.t("validation.endpointIsRequired"),
		path: ["endpoint"],
	})
	.refine(
		(data) => {
			// When using Entra ID, all three fields are required
			if (data._auth_type === "entra_id") {
				return isSecretVarSet(data.client_id) && isSecretVarSet(data.client_secret) && isSecretVarSet(data.tenant_id);
			}
			// Otherwise, if any Entra ID field is set, all three must be set
			const hasClientId = isSecretVarSet(data.client_id);
			const hasClientSecret = isSecretVarSet(data.client_secret);
			const hasTenantId = isSecretVarSet(data.tenant_id);
			const anyEntraField = hasClientId || hasClientSecret || hasTenantId;
			if (!anyEntraField) return true;
			return hasClientId && hasClientSecret && hasTenantId;
		},
		{
			error: () => i18n.t("validation.clientIdClientSecretAndTenantIdAreAllRequired"),
			path: ["client_id"],
		},
	);

// Vertex AWS Workload Identity Federation block. The audience is the only mandatory field; the
// service account, region and role hop are optional refinements of the exchange.
export const vertexAWSWorkloadIdentitySchema = z.object({
	audience: secretVarSchema.optional(),
	service_account_email: secretVarSchema.optional(),
	token_lifetime_seconds: z
		.number()
		.int(msg("validation.tokenLifetimeMustBeAWholeNumberOfSeconds"))
		.min(600, msg("validation.tokenLifetimeMustBeAtLeast600Seconds"))
		.max(43200, msg("validation.tokenLifetimeMustBeAtMost43200Seconds"))
		.optional(),
	aws_region: secretVarSchema.optional(),
	aws_role_arn: secretVarSchema.optional(),
});

// Cloud Storage bucket configuration for Vertex file and batch operations
export const gcsBucketConfigSchema = z.object({
	bucket_name: z.string().min(1, msg("validation.bucketNameIsRequired")),
	prefix: z.string().optional(),
});

export const batchGCSConfigSchema = z.object({
	buckets: z.array(gcsBucketConfigSchema).optional(),
});

// Vertex key config schema
export const vertexKeyConfigSchema = z
	.object({
		_auth_type: z.enum(["service_account", "service_account_json", "api_key", "aws_workload_identity"]).optional(),
		project_id: secretVarSchema.optional(),
		project_number: secretVarSchema.optional(),
		region: secretVarSchema.optional(),
		auth_credentials: secretVarSchema.optional(),
		force_single_region: z.boolean().optional(),
		use_session_routing: z.boolean().optional(),
		aws_workload_identity: vertexAWSWorkloadIdentitySchema.optional(),
		batch_gcs_config: batchGCSConfigSchema.optional(),
	})
	.refine((data) => isSecretVarSet(data.project_id), {
		error: () => i18n.t("validation.projectIdIsRequired"),
		path: ["project_id"],
	})
	.refine((data) => isSecretVarSet(data.region), {
		error: () => i18n.t("validation.regionIsRequired"),
		path: ["region"],
	})
	.refine(
		(data) => {
			// When using service_account_json auth, auth_credentials is required
			if (data._auth_type === "service_account_json") {
				return isSecretVarSet(data.auth_credentials);
			}
			return true;
		},
		{
			error: () => i18n.t("validation.authCredentialsIsRequiredForServiceAccountJsonAuthentication"),
			path: ["auth_credentials"],
		},
	)
	.refine(
		(data) => {
			// The federation tab hides every other credential input, so the audience is what
			// makes the key usable; without it the key would silently fall back to ADC.
			if (data._auth_type === "aws_workload_identity") {
				return isSecretVarSet(data.aws_workload_identity?.audience);
			}
			return true;
		},
		{
			error: () => i18n.t("validation.workloadIdentityPoolProviderAudienceIsRequired"),
			path: ["aws_workload_identity", "audience"],
		},
	)
	.refine(
		(data) => {
			// Federation and a credentials JSON are two different identities; never send both.
			if (isSecretVarSet(data.aws_workload_identity?.audience)) {
				return !isSecretVarSet(data.auth_credentials);
			}
			return true;
		},
		{
			error: () => i18n.t("validation.removeTheAuthCredentialsJsonWhenUsingAwsWorkloadIdentity"),
			path: ["auth_credentials"],
		},
	);

// S3 bucket configuration for Bedrock batch operations
export const s3BucketConfigSchema = z.object({
	bucket_name: z.string().min(1, msg("validation.bucketNameIsRequired")),
	prefix: z.string().optional(),
	is_default: z.boolean().optional(),
});

export const batchS3ConfigSchema = z.object({
	buckets: z.array(s3BucketConfigSchema).optional(),
	// Set in config.json or the API; the form has no control yet, so it only carries the value.
	allow_any_bucket: z.boolean().optional(),
});

// Interface VPC endpoint hosts, one per AWS endpoint service Bifrost dials for Bedrock.
export const bedrockEndpointsSchema = z.object({
	runtime: secretVarSchema.optional(),
	control_plane: secretVarSchema.optional(),
	mantle: secretVarSchema.optional(),
	agent_runtime: secretVarSchema.optional(),
	s3: secretVarSchema.optional(),
});

// Bedrock key config schema
export const bedrockKeyConfigSchema = z
	.object({
		_auth_type: z.enum(["iam_role", "explicit", "api_key"]).optional(),
		access_key: secretVarSchema.optional(),
		secret_key: secretVarSchema.optional(),
		session_token: secretVarSchema.optional(),
		region: secretVarSchema.optional(),
		role_arn: secretVarSchema.optional(),
		external_id: secretVarSchema.optional(),
		session_name: secretVarSchema.optional(),
		batch_role_arn: secretVarSchema.optional(),
		arn: secretVarSchema.optional(),
		project_id: secretVarSchema.optional(),
		batch_s3_config: batchS3ConfigSchema.optional(),
		endpoints: bedrockEndpointsSchema.optional(),
	})
	.refine(
		(data) => {
			// Region is required for Bedrock
			return isSecretVarSet(data.region);
		},
		{
			error: () => i18n.t("validation.regionIsRequired"),
			path: ["region"],
		},
	)
	.refine(
		(data) => {
			// When using explicit credentials, both access_key and secret_key are required
			if (data._auth_type === "explicit") {
				return isSecretVarSet(data.access_key) && isSecretVarSet(data.secret_key);
			}
			// Otherwise, if either is set both must be set
			const hasAccessKey = isSecretVarSet(data.access_key);
			const hasSecretKey = isSecretVarSet(data.secret_key);
			if (!hasAccessKey && !hasSecretKey) return true;
			return hasAccessKey && hasSecretKey;
		},
		{
			error: () => i18n.t("validation.bothAccessKeyAndSecretKeyAreRequiredForExplicit"),
			path: ["access_key"],
		},
	);

// Bedrock Mantle key config schema (SigV4 credentials; no ARN / batch S3 config)
export const bedrockMantleKeyConfigSchema = z
	.object({
		_auth_type: z.enum(["iam_role", "explicit", "api_key"]).optional(),
		access_key: secretVarSchema.optional(),
		secret_key: secretVarSchema.optional(),
		session_token: secretVarSchema.optional(),
		region: secretVarSchema.optional(),
		role_arn: secretVarSchema.optional(),
		external_id: secretVarSchema.optional(),
		session_name: secretVarSchema.optional(),
		project_id: secretVarSchema.optional(),
		endpoints: bedrockEndpointsSchema.optional(),
	})
	.refine((data) => isSecretVarSet(data.region), {
		error: () => i18n.t("validation.regionIsRequired"),
		path: ["region"],
	})
	.refine(
		(data) => {
			// Explicit auth must carry both keys; a region-only config fails at request time.
			if (data._auth_type === "explicit") {
				return isSecretVarSet(data.access_key) && isSecretVarSet(data.secret_key);
			}
			// If either access_key or secret_key is set, both must be set.
			const hasAccessKey = isSecretVarSet(data.access_key);
			const hasSecretKey = isSecretVarSet(data.secret_key);
			// IAM-role path: both keys empty is valid, but a lone session token cannot sign SigV4.
			if (!hasAccessKey && !hasSecretKey) return !isSecretVarSet(data.session_token);
			return hasAccessKey && hasSecretKey;
		},
		{
			error: () => i18n.t("validation.bothAccessKeyAndSecretKeyAreRequiredForExplicit"),
			path: ["access_key"],
		},
	);

// SageMaker key config schema: AWS credentials Bifrost mints the endpoint bearer token from,
// or a pre-minted token in the key value (api_key auth).
export const sageMakerKeyConfigSchema = z
	.object({
		_auth_type: z.enum(["iam_role", "explicit", "api_key"]).optional(),
		access_key: secretVarSchema.optional(),
		secret_key: secretVarSchema.optional(),
		session_token: secretVarSchema.optional(),
		region: secretVarSchema.optional(),
		role_arn: secretVarSchema.optional(),
		external_id: secretVarSchema.optional(),
		session_name: secretVarSchema.optional(),
		endpoints: z.object({ runtime: secretVarSchema.optional() }).optional(),
	})
	.refine((data) => isSecretVarSet(data.region), {
		...msg("validation.regionIsRequired"),
		path: ["region"],
	})
	.refine(
		(data) => {
			if (data._auth_type === "explicit") {
				return isSecretVarSet(data.access_key) && isSecretVarSet(data.secret_key);
			}
			const hasAccessKey = isSecretVarSet(data.access_key);
			const hasSecretKey = isSecretVarSet(data.secret_key);
			// Default-chain path: both keys empty is valid, but a lone session token cannot mint a token.
			if (!hasAccessKey && !hasSecretKey) return !isSecretVarSet(data.session_token);
			return hasAccessKey && hasSecretKey;
		},
		{
			...msg("validation.bothAccessKeyAndSecretKeyAreRequiredForExplicit"),
			path: ["access_key"],
		},
	);

// VLLM key config schema
export const vllmKeyConfigSchema = z
	.object({
		url: secretVarSchema.optional(),
		model_name: z.string().trim().min(1, msg("validation.modelNameIsRequired")),
	})
	.refine((data) => isSecretVarSet(data.url), {
		error: () => i18n.t("validation.serverUrlIsRequired"),
		path: ["url"],
	});

export const replicateKeyConfigSchema = z.object({
	use_deployments_endpoint: z.boolean().optional(),
});

// A secret that resolves elsewhere cannot have its shape judged here, so format checks apply
// only to literals.
//
// Only a non-empty `ref` counts as indirect. The `type` tag alone is not enough: a payload
// like { value: "not-numeric", ref: "", type: "env" } still carries its value inline, and
// trusting the tag would let any malformed literal skip every check below.
const isSecretVarRef = (v: { value?: string; ref?: string; type?: string } | undefined): boolean => !!v?.ref?.trim();

// A stored secret comes back from the API masked ("******" or "1234****...****5678"), and the
// edit form round-trips that mask untouched so the server keeps the original. Judging the
// mask's shape would fail every edit of a key whose credentials were not all retyped.
//
// isRedacted also treats env./vault. prefixes as hidden, but here references live in `ref`.
// With no ref the server stores an "env.x" value as plain text, so it gets checked like one.
const isSecretVarMasked = (v: { value?: string; ref?: string; type?: string } | undefined): boolean => {
	const value = v?.value ?? "";
	if (value.startsWith("env.") || value.startsWith("vault.")) return false;
	return isRedacted(value);
};

// The id_jag fields resourceCredentialResendRequired compares.
interface IDJAGResourceTarget {
	audience?: string;
	resource_token_endpoint?: string;
	resource_assertion_audience?: string;
	resource_client_secret?: { value?: string; ref?: string; type?: string };
	resource_private_key?: { value?: string; ref?: string; type?: string };
}

// resourceCredentialResendMessage explains why a saved secret or key must be typed again.
export const resourceCredentialResendMessage = () => i18n.t("validation.mcp.credentialResend");

// resourceCredentialResendRequired mirrors the server's rule: an edit that changes where the
// upstream credential is sent (the audience it is discovered from, the token endpoint, or the
// client assertion's audience) must carry a saved literal secret or key again rather than its
// mask. It returns the field to re-enter, or undefined when the edit can be saved as is.
export function resourceCredentialResendRequired(
	saved: IDJAGResourceTarget | undefined,
	edited: IDJAGResourceTarget | undefined,
): "resource_client_secret" | "resource_private_key" | undefined {
	if (!saved || !edited) return undefined;
	const same = (a?: string, b?: string) => (a ?? "").trim() === (b ?? "").trim();
	const targetChanged =
		!same(saved.audience, edited.audience) ||
		!same(saved.resource_token_endpoint, edited.resource_token_endpoint) ||
		!same(saved.resource_assertion_audience, edited.resource_assertion_audience);
	if (!targetChanged) return undefined;
	if (isSavedLiteral(edited.resource_client_secret)) return "resource_client_secret";
	if (isSavedLiteral(edited.resource_private_key)) return "resource_private_key";
	return undefined;
}

// A credential kept as an env or vault reference is resent as the reference, which the server
// accepts; only a saved literal, shown masked, has to be typed again.
const isSavedLiteral = (v?: { value?: string; ref?: string; type?: string }) => !v?.ref?.trim() && isSecretVarMasked(v);

// The client_credentials fields clientCredentialsResendRequired compares.
interface ClientCredentialsTarget {
	token_url?: string;
	assertion_audience?: string;
	client_secret?: { value?: string; ref?: string; type?: string };
	private_key?: { value?: string; ref?: string; type?: string };
}

// clientCredentialsResendMessage explains why a saved secret or key must be typed again.
export const clientCredentialsResendMessage = () => i18n.t("registry.clientCredentials.credentialResend", { ns: "mcp" });

// clientCredentialsResendRequired is resourceCredentialResendRequired for a client_credentials
// block: a changed token URL (an emptied one is discovered again) or assertion audience needs the
// saved literal secret or key typed again. It returns the field to re-enter, or undefined.
export function clientCredentialsResendRequired(
	saved: ClientCredentialsTarget | undefined,
	edited: ClientCredentialsTarget | undefined,
): "client_secret" | "private_key" | undefined {
	if (!saved || !edited) return undefined;
	const same = (a?: string, b?: string) => (a ?? "").trim() === (b ?? "").trim();
	if (same(saved.token_url, edited.token_url) && same(saved.assertion_audience, edited.assertion_audience)) return undefined;
	if (isSavedLiteral(edited.client_secret)) return "client_secret";
	if (isSavedLiteral(edited.private_key)) return "private_key";
	return undefined;
}

// The per_user_oauth fields perUserOAuthSecretResendRequired compares.
interface PerUserOAuthTarget {
	authorization_server_metadata_url?: string;
	authorize_url?: string;
	token_url?: string;
	registration_url?: string;
	client_secret?: { value?: string; ref?: string; type?: string };
	use_client_metadata_document?: boolean;
}

// perUserOAuthSecretResendRequired mirrors the server's rule for a per_user_oauth block: when the
// saved block has a literal client secret (its mask) and an edit changes the metadata, authorize,
// token or registration URL, or the agent card URL (agentCardMoved), from which endpoints left
// empty are discovered, the edit must carry a newly entered secret or a reference, since the saved
// secret was never sent to the new destination. The mask or no secret at all is refused then; a
// block saved without a secret, or with a reference, needs none, and neither does an edit that
// switches to the client metadata document, which carries no secret.
export function perUserOAuthSecretResendRequired(
	saved: PerUserOAuthTarget | undefined,
	edited: PerUserOAuthTarget | undefined,
	agentCardMoved = false,
): boolean {
	if (!saved || !edited || edited.use_client_metadata_document || !isSavedLiteral(saved.client_secret)) return false;
	if (isSecretVarSet(edited.client_secret) && !isSavedLiteral(edited.client_secret)) return false;
	const same = (a?: string, b?: string) => (a ?? "").trim() === (b ?? "").trim();
	return (
		agentCardMoved ||
		!same(saved.authorization_server_metadata_url, edited.authorization_server_metadata_url) ||
		!same(saved.authorize_url, edited.authorize_url) ||
		!same(saved.token_url, edited.token_url) ||
		!same(saved.registration_url, edited.registration_url)
	);
}

// oauthKeyConfigComplete reports whether the block carries a usable credential for its grant.
// It is the check the outer key schema uses to decide whether an empty key value is fine.
export const oauthKeyConfigComplete = (data: Record<string, unknown> | undefined): boolean => {
	if (!data) return false;
	const d = data as {
		grant_type?: string;
		token_url?: { value?: string; ref?: string };
		client_id?: { value?: string; ref?: string };
		client_secret?: { value?: string; ref?: string };
		private_key?: { value?: string; ref?: string };
		issuer?: string;
		audience?: string;
	};
	if (!isSecretVarSet(d.token_url)) return false;
	if (d.grant_type === "client_credentials") return isSecretVarSet(d.client_id) && isSecretVarSet(d.client_secret);
	if (d.grant_type === "jwt_bearer") return isSecretVarSet(d.private_key) && !!d.issuer?.trim() && !!d.audience?.trim();
	return false;
};

const ASYMMETRIC_PEM_PRIVATE_KEY = /^-----BEGIN (RSA PRIVATE KEY|EC PRIVATE KEY|PRIVATE KEY)-----\s*\n([\s\S]*?)\n\s*-----END \1-----$/;
const isLiteralAsymmetricPEM = (v: { value?: string; ref?: string; type?: string } | undefined): boolean => {
	if (!isSecretVarSet(v)) return true;
	if (isSecretVarRef(v) || isSecretVarMasked(v)) return true;
	const body = (v?.value ?? "").replace(/\\n/g, "\n").trim();
	const match = ASYMMETRIC_PEM_PRIVATE_KEY.exec(body);
	return !!match && isCompleteDERSequence(match[2]);
};
// isCompleteDERSequence reports whether a PEM body decodes to exactly one DER SEQUENCE, the outer
// shape of every RSA and EC private key encoding the server accepts. A pasted key cut short keeps
// its markers and still decodes, but its declared length no longer matches, which is what the
// server's parser rejects at save. The full key structure is left to the server.
const isCompleteDERSequence = (b64: string): boolean => {
	let bytes: string;
	try {
		bytes = atob(b64.replace(/\s+/g, ""));
	} catch {
		return false;
	}
	if (bytes.length < 2 || bytes.charCodeAt(0) !== 0x30) return false;
	const first = bytes.charCodeAt(1);
	if (first < 0x80) return 2 + first === bytes.length;
	const lengthBytes = first & 0x7f;
	if (lengthBytes < 1 || lengthBytes > 3 || bytes.length < 2 + lengthBytes) return false;
	let length = 0;
	for (let i = 0; i < lengthBytes; i++) length = length * 256 + bytes.charCodeAt(2 + i);
	return 2 + lengthBytes + length === bytes.length;
};
const parseLiteralURL = (v: { value?: string; ref?: string; type?: string } | undefined): URL | undefined => {
	try {
		return new URL((v?.value ?? "").trim());
	} catch {
		return undefined;
	}
};
// Mirrors the server: the URL is shown in plain text wherever the key is read back, so it may
// not hide a credential, and a token endpoint takes its parameters through extra_params.
const literalURLCarriesForbiddenParts = (v: { value?: string; ref?: string; type?: string } | undefined): boolean => {
	if (!isSecretVarSet(v)) return false;
	if (isSecretVarRef(v) || isSecretVarMasked(v)) return false;
	const u = parseLiteralURL(v);
	return !!u && (u.username !== "" || u.password !== "" || u.search !== "" || u.hash !== "");
};
// hasHTTPSOrLoopbackScheme accepts https URLs, and plain http only on a loopback host, for local
// testing. Same loopback rule as the server (net.IP.IsLoopback): any 127.x.x.x, ::1, or localhost.
// The server re-checks every URL and refuses private targets when it connects; this only lets the
// form reject a value the server would refuse.
const hasHTTPSOrLoopbackScheme = (raw: string): boolean => {
	try {
		const u = new URL(raw.trim());
		if (u.protocol === "https:") return u.hostname !== "";
		const host = u.hostname.toLowerCase();
		return (
			u.protocol === "http:" &&
			(host === "localhost" || host === "[::1]" || host === "::1" || /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(host))
		);
	} catch {
		return false;
	}
};

// isHTTPSOrLoopbackURL is hasHTTPSOrLoopbackScheme for the id_jag URLs, which the server also
// refuses when they carry credentials or a fragment.
export const isHTTPSOrLoopbackURL = (raw: string): boolean => {
	try {
		const u = new URL(raw.trim());
		if (u.username !== "" || u.password !== "" || u.hash !== "") return false;
	} catch {
		return false;
	}
	return hasHTTPSOrLoopbackScheme(raw);
};

// isLiteralHTTPSOrLoopbackURL checks only the scheme: the OAuth token URL's credentials, query and
// fragment are reported separately, pointing at extra_params.
const isLiteralHTTPSOrLoopbackURL = (v: { value?: string; ref?: string; type?: string } | undefined): boolean => {
	if (!isSecretVarSet(v)) return true;
	if (isSecretVarRef(v) || isSecretVarMasked(v)) return true;
	return hasHTTPSOrLoopbackScheme(v?.value ?? "");
};

// isLiteralHTTPSURL mirrors BasetenAliasCfg.Validate: a literal deployment URL must be an
// absolute https URL with a host and no userinfo, query or fragment. References and masked values pass; the server resolves them.
// The literal must spell out "https://" and a host: the browser parser reads "https:///host"
// or "https:host" as having that host, while Go's url.Parse finds none and rejects it.
export const isLiteralHTTPSURL = (v: { value?: string; ref?: string; type?: string } | undefined): boolean => {
	if (!isSecretVarSet(v)) return true;
	if (isSecretVarRef(v) || isSecretVarMasked(v)) return true;
	if (!/^https:\/\/[^/\\]/i.test((v?.value ?? "").trim())) return false;
	const u = parseLiteralURL(v);
	return !!u && u.protocol === "https:" && u.hostname !== "" && u.username === "" && u.password === "" && u.search === "" && u.hash === "";
};

// OAuth key config schema. Honoured by openai-based providers: the key value may be empty
// when this block is whole for its grant. Literal values are shape-checked so a typo fails in
// the form rather than at the first inference call; references resolve elsewhere.
export const oauthKeyConfigSchema = z
	.object({
		_auth_type: z.enum(["api_key", "oauth"]).optional(),
		grant_type: z.enum(["client_credentials", "jwt_bearer"]).optional(),
		token_url: secretVarSchema.optional(),
		client_id: secretVarSchema.optional(),
		client_secret: secretVarSchema.optional(),
		private_key: secretVarSchema.optional(),
		scopes: z.array(z.string()).optional(),
		audience: z.string().optional(),
		issuer: z.string().optional(),
		subject: z.string().optional(),
		key_id: z.string().optional(),
		signing_algorithm: z.enum(["RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512"]).optional(),
		auth_style: z.enum(["header", "body"]).optional(),
		extra_params: z.record(z.string(), z.string()).optional(),
		// Range-checked in superRefine, only while JWT bearer is active: the field is hidden on
		// the other tabs, and a stale value in it must not block saving. 0 means "default".
		assertion_lifetime_seconds: z.number().int().optional(),
	})
	.superRefine((data, ctx) => {
		// The API-key tab leaves this block inert; only an OAuth block is checked.
		if (data._auth_type === "api_key") return;
		const started =
			data._auth_type === "oauth" ||
			isSecretVarSet(data.token_url) ||
			isSecretVarSet(data.client_id) ||
			isSecretVarSet(data.client_secret) ||
			isSecretVarSet(data.private_key);
		if (!started) return;
		if (!data.grant_type) {
			ctx.addIssue({ code: "custom", path: ["grant_type"], message: i18n.t("validation.chooseAGrantType") });
		}
		if (!isSecretVarSet(data.token_url)) {
			ctx.addIssue({ code: "custom", path: ["token_url"], message: i18n.t("validation.tokenUrlIsRequired") });
		} else if (!isLiteralHTTPSOrLoopbackURL(data.token_url)) {
			ctx.addIssue({ code: "custom", path: ["token_url"], message: i18n.t("validation.tokenUrlMustBeAnHttpsUrl") });
		} else if (literalURLCarriesForbiddenParts(data.token_url)) {
			ctx.addIssue({
				code: "custom",
				path: ["token_url"],
				message: i18n.t("validation.tokenUrlMustNotCarryUserinfoAQueryOrA"),
			});
		}
		if (data.grant_type === "client_credentials") {
			if (!isSecretVarSet(data.client_id)) {
				ctx.addIssue({ code: "custom", path: ["client_id"], message: i18n.t("validation.clientIdIsRequiredForClientCredentials") });
			}
			if (!isSecretVarSet(data.client_secret)) {
				ctx.addIssue({ code: "custom", path: ["client_secret"], message: i18n.t("validation.clientSecretIsRequiredForClientCredentials") });
			}
		}
		if (data.grant_type === "jwt_bearer") {
			if (!isSecretVarSet(data.private_key)) {
				ctx.addIssue({ code: "custom", path: ["private_key"], message: i18n.t("validation.privateKeyIsRequiredForJwtBearer") });
			} else if (!isLiteralAsymmetricPEM(data.private_key)) {
				ctx.addIssue({ code: "custom", path: ["private_key"], message: i18n.t("validation.privateKeyMustBeAnRsaOrEcPemBlock") });
			}
			if (!data.issuer?.trim()) {
				ctx.addIssue({ code: "custom", path: ["issuer"], message: i18n.t("validation.issuerIsRequiredForJwtBearer") });
			}
			if (!data.audience?.trim()) {
				ctx.addIssue({ code: "custom", path: ["audience"], message: i18n.t("validation.audienceIsRequiredForJwtBearer") });
			}
			const lifetime = data.assertion_lifetime_seconds;
			if (lifetime !== undefined && lifetime !== 0 && (lifetime < 1 || lifetime > 3600)) {
				ctx.addIssue({
					code: "custom",
					path: ["assertion_lifetime_seconds"],
					message: i18n.t("validation.assertionLifetimeMustBeBetween1And3600Seconds0"),
				});
			}
		}
	});

// Anthropic Workload Identity Federation block. Values are not shape-checked: each one may be a
// reference, and the server is the authority on ID formats.
export const anthropicWorkloadIdentitySchema = z.object({
	federation_rule_id: secretVarSchema.optional(),
	organization_id: secretVarSchema.optional(),
	service_account_id: secretVarSchema.optional(),
	workspace_id: secretVarSchema.optional(),
	identity_source: z
		.object({
			type: z.enum(["file", "inline"]).optional(),
			path: secretVarSchema.optional(),
			token: secretVarSchema.optional(),
		})
		.optional(),
});

type IdentitySourceInput = NonNullable<z.input<typeof anthropicWorkloadIdentitySchema>["identity_source"]>;

// identitySourceType is the source's type, or the one its fields imply when a reset dropped it.
export const identitySourceType = (src: IdentitySourceInput | undefined): "file" | "inline" =>
	src?.type ?? (isSecretVarSet(src?.token) && !isSecretVarSet(src?.path) ? "inline" : "file");

// anthropicWorkloadIdentityComplete reports whether the block can federate on its own: the three
// IDs plus the field its identity source type needs. The outer key schema uses it to decide whether
// an empty key value is fine when the UI discriminator is absent.
export const anthropicWorkloadIdentityComplete = (data: Record<string, unknown> | null | undefined): boolean => {
	if (!data) return false;
	const d = data as z.input<typeof anthropicWorkloadIdentitySchema>;
	if (!isSecretVarSet(d.federation_rule_id) || !isSecretVarSet(d.organization_id) || !isSecretVarSet(d.service_account_id)) {
		return false;
	}
	const src = d.identity_source;
	return identitySourceType(src) === "file" ? isSecretVarSet(src?.path) : isSecretVarSet(src?.token);
};

// Anthropic key config schema. On the workload identity method the key value is empty, so the
// block must be whole: the server rejects a missing ID or an identity source without its field.
export const anthropicKeyConfigSchema = z
	.object({
		_auth_type: z.enum(["api_key", "workload_identity"]).optional(),
		workload_identity: anthropicWorkloadIdentitySchema.optional(),
	})
	.superRefine((data, ctx) => {
		// The API-key tab leaves the block inert; it is dropped on save.
		if (data._auth_type === "api_key") return;
		if (data._auth_type !== "workload_identity" && !data.workload_identity) return;
		const wif = data.workload_identity;
		const required = [
			["federation_rule_id", "validation.federationRuleIdIsRequired"],
			["organization_id", "validation.organizationIdIsRequired"],
			["service_account_id", "validation.serviceAccountIdIsRequired"],
		] as const;
		for (const [field, key] of required) {
			if (!isSecretVarSet(wif?.[field])) {
				ctx.addIssue({ code: "custom", path: ["workload_identity", field], message: i18n.t(key) });
			}
		}
		const src = wif?.identity_source;
		if (identitySourceType(src) === "file") {
			if (!isSecretVarSet(src?.path)) {
				ctx.addIssue({
					code: "custom",
					path: ["workload_identity", "identity_source", "path"],
					message: i18n.t("validation.tokenFilePathIsRequired"),
				});
			}
		} else if (!isSecretVarSet(src?.token)) {
			ctx.addIssue({
				code: "custom",
				path: ["workload_identity", "identity_source", "token"],
				message: i18n.t("validation.identityTokenIsRequired"),
			});
		}
	});

// Ollama key config schema
export const ollamaKeyConfigSchema = z
	.object({
		url: secretVarSchema.optional(),
	})
	.refine((data) => isSecretVarSet(data.url), {
		error: () => i18n.t("validation.serverUrlIsRequired"),
		path: ["url"],
	});

// SGL key config schema
export const sglKeyConfigSchema = z
	.object({
		url: secretVarSchema.optional(),
	})
	.refine((data) => isSecretVarSet(data.url), {
		error: () => i18n.t("validation.serverUrlIsRequired"),
		path: ["url"],
	});

// Cloudflare key config schema
export const cloudflareKeyConfigSchema = z
	.object({
		account_id: secretVarSchema.optional(),
	})
	.refine((data) => isSecretVarSet(data.account_id), {
		error: () => i18n.t("validation.accountIdIsRequired"),
		path: ["account_id"],
	});

// Databricks key config schema
export const databricksKeyConfigSchema = z
	.object({
		workspace_url: secretVarSchema.optional(),
		api_format: z.enum(["auto", "model_serving", "ai_gateway"]).optional(),
		client_id: secretVarSchema.optional(),
		client_secret: secretVarSchema.optional(),
		forward_gateway_tags: z.boolean().optional(),
		scopes: z.array(z.string()).optional(),
		// UI-only discriminator, mirroring the azure/vertex/bedrock key forms.
		_auth_type: z.enum(["pat", "oauth_m2m"]).optional(),
	})
	.refine((data) => isSecretVarSet(data.workspace_url), {
		error: () => i18n.t("validation.workspaceUrlIsRequired"),
		path: ["workspace_url"],
	})
	// The OAuth M2M tab hides the token field, so a key saved from it needs the whole service
	// principal or it has no credentials at all. Mirrors the Azure Entra ID rule.
	.refine((data) => data._auth_type !== "oauth_m2m" || (isSecretVarSet(data.client_id) && isSecretVarSet(data.client_secret)), {
		error: () => i18n.t("validation.clientIdAndClientSecretAreBothRequiredForOauth"),
		path: ["client_id"],
	})
	// A service principal only authenticates as a pair; half of one is always a misconfiguration.
	.refine((data) => isSecretVarSet(data.client_id) === isSecretVarSet(data.client_secret), {
		error: () => i18n.t("validation.clientIdAndClientSecretMustBeSetTogether"),
		path: ["client_secret"],
	});

// Model family enum schema — must mirror schemas.ModelFamily in Go.
// Request-side values of Go's schemas.BifrostServiceTier.
export const serviceTierSchema = z.enum(["auto", "default", "flex", "priority", "fast", "ultrafast"]);

export const modelFamilySchema = z.enum([
	"anthropic",
	"openai",
	"mistral",
	"cohere",
	"gemini",
	"gemma",
	"llama",
	"imagen",
	"veo",
	"nova",
	"titan",
]);

// AliasConfig schema — mirrors schemas.AliasConfig with the embedded
// provider sub-configs flattened to top-level optional fields (matches Go's
// embedded-pointer-struct JSON output).
const aliasConfigObjectSchema = z.object({
	model_id: z.string().trim().min(1, msg("validation.modelIdIsRequired")),
	model_name: z.string().trim().optional(),
	model_family: modelFamilySchema.optional(),
	description: z.string().optional(),
	region: secretVarSchema.optional(),
	// Azure overrides
	api_version: z.string().optional(),
	anthropic_version: z.string().optional(),
	endpoint: secretVarSchema.optional(),
	use_speech_endpoints: z.boolean().optional(),
	use_voice_live_endpoints: z.boolean().optional(),
	// Shared per-alias project override (Vertex / Bedrock / Bedrock Mantle)
	project_id: secretVarSchema.optional(),
	// Vertex overrides
	project_number: secretVarSchema.optional(),
	force_single_region: z.boolean().optional(),
	vertex_endpoint: z
		.object({
			endpoint_id: z.string().regex(/^[A-Za-z0-9_-]+$/, msg("validation.vertexEndpointId")),
			format: z.enum(["openai_chat"]),
			method: z.enum(["raw_predict", "chat_completions"]).optional(),
		})
		.optional(),
	// Bedrock overrides
	inference_profile_arn: secretVarSchema.optional(),
	// Replicate overrides
	use_deployments_endpoint: z.boolean().optional(),
	// Baseten overrides
	deployment_url: secretVarSchema.optional().refine(isLiteralHTTPSURL, msg("validation.basetenDeploymentUrl")),
	use_anthropic_endpoints: z.boolean().optional(),
	use_openai_endpoints: z.boolean().optional(),
	service_tier: serviceTierSchema.optional(),
});

// The Go server emits the legacy string wire shape (`{"my-alias": "model-id"}`)
// for aliases that only carry ModelID — see AliasConfig.MarshalJSON. Accept
// both shapes here so edit-time validation doesn't reject hydrated state.
export const aliasConfigSchema = z.preprocess(
	(value) => (typeof value === "string" ? { model_id: value } : value),
	aliasConfigObjectSchema,
);

// Model provider key schema
export const modelProviderKeySchema = z
	.object({
		id: z.string().min(1, msg("validation.idIsRequired")),
		name: z.string().min(1, msg("validation.nameIsRequired")),
		value: secretVarSchema.optional(),
		models: z.array(z.string()).optional().default(["*"]),
		blacklisted_models: z.array(z.string()).default([]).optional(),
		weight: z
			.union([z.number(), z.string()])
			.transform((val, ctx) => {
				if (typeof val === "number") return val;
				if (val.trim() === "") return 1.0;
				// Use Number() rather than parseFloat() so that strings like "0.5abc"
				// are rejected outright instead of silently parsing to 0.5.
				const num = Number(val);
				if (!Number.isFinite(num)) {
					ctx.addIssue({
						code: "custom",
						message: i18n.t("validation.weightMustBeAValidNumberBetween0And1"),
					});
					return z.NEVER;
				}
				return num;
			})
			.pipe(
				z.number().min(0, msg("validation.weightMustBeEqualToOrGreaterThan0")).max(1, msg("validation.weightMustBeEqualToOrLessThan1")),
			),
		aliases: z
			.record(z.string(), aliasConfigSchema)
			.optional()
			.refine(
				(value) => !value || Object.entries(value).every(([name, cfg]) => !validatePatternAlias(name, cfg.model_id, cfg.model_name)),
				msg("validation.deploymentPatternInvalid"),
			),
		azure_key_config: azureKeyConfigSchema.optional(),
		vertex_key_config: vertexKeyConfigSchema.optional(),
		bedrock_key_config: bedrockKeyConfigSchema.optional(),
		bedrock_mantle_key_config: bedrockMantleKeyConfigSchema.optional(),
		sagemaker_key_config: sageMakerKeyConfigSchema.optional(),
		vllm_key_config: vllmKeyConfigSchema.optional(),
		replicate_key_config: replicateKeyConfigSchema.optional(),
		ollama_key_config: ollamaKeyConfigSchema.optional(),
		sgl_key_config: sglKeyConfigSchema.optional(),
		databricks_key_config: databricksKeyConfigSchema.optional(),
		cloudflare_key_config: cloudflareKeyConfigSchema.optional(),
		oauth_key_config: oauthKeyConfigSchema.optional(),
		anthropic_key_config: anthropicKeyConfigSchema.optional(),
		use_for_batch_api: z.boolean().optional(),
		// Tri-state: null/absent inherits, true forces content off, false forces it on.
		disable_content_logging: z.boolean().nullable().optional(),
		use_anthropic_endpoints: z.boolean().optional(),
		use_openai_endpoints: z.boolean().optional(),
		// null clears a stored tier: the key update API keeps every field the payload omits.
		service_tier: serviceTierSchema.nullable().optional(),
		enabled: z.boolean().optional(),
	})
	.refine(
		(data) => {
			if (data.vllm_key_config || data.ollama_key_config || data.sgl_key_config) {
				return true;
			}
			// An OAuth-minted key needs no value. Decided from the credentials when the UI
			// discriminator is absent, for the same reset reason as Databricks below.
			if (data.oauth_key_config) {
				if (data.oauth_key_config._auth_type === "oauth") {
					return true;
				}
				if (data.oauth_key_config._auth_type === undefined && oauthKeyConfigComplete(data.oauth_key_config)) {
					return true;
				}
			}
			// A workload identity key federates its credential and carries no value; same
			// discriminator-absent inference as OAuth above.
			if (data.anthropic_key_config) {
				if (data.anthropic_key_config._auth_type === "workload_identity") {
					return true;
				}
				if (
					data.anthropic_key_config._auth_type === undefined &&
					anthropicWorkloadIdentityComplete(data.anthropic_key_config.workload_identity)
				) {
					return true;
				}
			}
			// Databricks authenticates with a personal access token (the key value) or with an
			// OAuth M2M service principal; only require a key value on the token path.
			// Decided from the credentials themselves rather than from _auth_type: the form
			// re-seeds that discriminator only on mount, so a reset (which the key form does
			// when the key resolves asynchronously) leaves it undefined on an M2M key that is
			// perfectly valid.
			if (data.databricks_key_config) {
				const databricks = data.databricks_key_config;
				if (databricks._auth_type === "oauth_m2m") {
					return true;
				}
				// Only infer the M2M path from the credentials when the discriminator is absent;
				// an explicit token method must still carry a token.
				if (databricks._auth_type === undefined && (isSecretVarSet(databricks.client_id) || isSecretVarSet(databricks.client_secret))) {
					return true;
				}
				return isSecretVarSet(data.value);
			}
			// Bedrock Mantle authenticates via SigV4 (its key config) or a Bearer key — only require
			// a top-level API key when the user explicitly chose the api_key auth method.
			if (data.bedrock_mantle_key_config) {
				if (data.bedrock_mantle_key_config._auth_type === "api_key") {
					return isSecretVarSet(data.value);
				}
				return true;
			}
			// SageMaker mints a bearer token from AWS credentials; a key value (a pre-minted
			// token) is only required when the user chose the api_key auth method.
			if (data.sagemaker_key_config) {
				if (data.sagemaker_key_config._auth_type === "api_key") {
					return isSecretVarSet(data.value);
				}
				return true;
			}
			// Azure requires API key only when using api_key auth
			if (data.azure_key_config) {
				if (data.azure_key_config._auth_type === "api_key") {
					return isSecretVarSet(data.value);
				}
				return true;
			}
			// Bedrock only requires API key when using api_key auth
			if (data.bedrock_key_config) {
				if (data.bedrock_key_config._auth_type === "api_key") {
					return isSecretVarSet(data.value);
				}
				return true;
			}
			// Vertex requires API key only when using api_key auth
			if (data.vertex_key_config) {
				if (data.vertex_key_config._auth_type === "api_key") {
					return isSecretVarSet(data.value);
				}
				return true;
			}
			// Otherwise, value is required
			return isSecretVarSet(data.value);
		},
		{
			error: () => i18n.t("validation.apiKeyIsRequired"),
			path: ["value"],
		},
	);

// Network config schema
export const networkConfigSchema = z
	.object({
		base_url: z.union([z.string().url(msg("validation.validUrl")), z.string().length(0)]).optional(),
		extra_headers: z.record(z.string(), z.string()).optional(),
		default_request_timeout_in_seconds: z
			.number()
			.min(1, msg("validation.timeoutMustBeGreaterThan0Seconds"))
			.max(3600, msg("validation.timeoutMustBeLessThan3600Seconds")),
		max_retries: z.number().min(0, msg("validation.maxRetriesMustBeGreaterThan0")).max(10, msg("validation.maxRetriesMustBeLessThan10")),
		retry_backoff_initial: z.number().min(100),
		retry_backoff_max: z.number().min(100),
		insecure_skip_verify: z.boolean().optional(),
		ca_cert_pem: secretVarSchema.optional(),
		stream_idle_timeout_in_seconds: z
			.number()
			.int(msg("validation.streamIdleTimeoutMustBeAWholeNumberOfSeconds"))
			.min(5, msg("validation.streamIdleTimeoutMustBeAtLeast5Seconds"))
			.max(3600, msg("validation.streamIdleTimeoutMustBeAtMost3600SecondsI"))
			.optional(),
		keep_alive_timeout_in_seconds: z
			.number()
			.int(msg("validation.keepAliveTimeoutMustBeAWholeNumberOfSeconds"))
			.min(1, msg("validation.keepAliveTimeoutMustBeAtLeast1Second"))
			.max(3600, msg("validation.keepAliveTimeoutMustBeAtMost3600SecondsI"))
			.optional(),
		max_conns_per_host: z
			.number()
			.int(msg("validation.maxConnectionsMustBeAWholeNumber"))
			.min(1, msg("validation.maxConnectionsMustBeAtLeast1"))
			.max(10000, msg("validation.maxConnectionsMustBeAtMost10000"))
			.optional(),
		enforce_http2: z.boolean().optional(),
		http2_ping_interval_in_seconds: z
			.number()
			.int(msg("validation.http2PingIntervalMustBeAWholeNumberOf"))
			.min(0, msg("validation.http2PingIntervalMustBeAtLeast0Seconds"))
			.max(3600, msg("validation.http2PingIntervalMustBeAtMost3600Seconds"))
			.optional(),
		allow_private_network: z.boolean().optional(),
	})
	.refine((d) => d.retry_backoff_initial <= d.retry_backoff_max, {
		error: () => i18n.t("validation.retryBackoffInitialMustBeRetryBackoffMax"),
		path: ["retry_backoff_initial"],
	});

// Network form schema - more lenient for form inputs
export const networkFormConfigSchema = z
	.object({
		base_url: z
			.union([
				z
					.string()
					.url(msg("validation.validUrl"))
					.refine((url) => url.startsWith("https://") || url.startsWith("http://"), {
						error: () => i18n.t("validation.mustBeAValidHttpOrHttpsUrl"),
					}),
				z.string().length(0),
			])
			.optional(),
		extra_headers: z.record(z.string(), secretVarSchema).optional(),
		default_request_timeout_in_seconds: z.coerce
			.number(msg("validation.timeoutMustBeANumber"))
			.min(1, msg("validation.timeoutMustBeGreaterThan0Seconds"))
			.max(172800, msg("validation.timeoutMustBeLessThan172800SecondsIE48")),
		max_retries: z.coerce
			.number(msg("validation.maxRetriesMustBeANumber"))
			.min(0, msg("validation.maxRetriesMustBeGreaterThan0"))
			.max(10, msg("validation.maxRetriesMustBeLessThan10")),
		retry_backoff_initial: z.coerce
			.number(msg("validation.retryBackoffInitialMustBeANumber"))
			.min(100, msg("validation.retryBackoffInitialMustBeAtLeast100ms"))
			.max(1000000, msg("validation.retryBackoffInitialMustBeAtMost1000000ms")),
		retry_backoff_max: z.coerce
			.number(msg("validation.retryBackoffMaxMustBeANumber"))
			.min(100, msg("validation.retryBackoffMaxMustBeAtLeast100ms"))
			.max(1000000, msg("validation.retryBackoffMaxMustBeAtMost1000000ms")),
		insecure_skip_verify: z.boolean().optional(),
		ca_cert_pem: secretVarSchema.optional(),
		stream_idle_timeout_in_seconds: z.coerce
			.number(msg("validation.streamIdleTimeoutMustBeANumber"))
			.int(msg("validation.streamIdleTimeoutMustBeAWholeNumberOfSeconds"))
			.min(5, msg("validation.streamIdleTimeoutMustBeAtLeast5Seconds"))
			.max(3600, msg("validation.streamIdleTimeoutMustBeAtMost3600SecondsI"))
			.optional(),
		keep_alive_timeout_in_seconds: z.coerce
			.number(msg("validation.keepAliveTimeoutMustBeANumber"))
			.int(msg("validation.keepAliveTimeoutMustBeAWholeNumberOfSeconds"))
			.min(1, msg("validation.keepAliveTimeoutMustBeAtLeast1Second"))
			.max(3600, msg("validation.keepAliveTimeoutMustBeAtMost3600SecondsI"))
			.optional(),
		max_conns_per_host: z.coerce
			.number(msg("validation.maxConnectionsMustBeANumber"))
			.int(msg("validation.maxConnectionsMustBeAWholeNumber"))
			.min(1, msg("validation.maxConnectionsMustBeAtLeast1"))
			.max(10000, msg("validation.maxConnectionsMustBeAtMost10000"))
			.optional(),
		enforce_http2: z.boolean().optional(),
		http2_ping_interval_in_seconds: z.coerce
			.number(msg("validation.http2PingIntervalMustBeANumber"))
			.int(msg("validation.http2PingIntervalMustBeAWholeNumberOf"))
			.min(0, msg("validation.http2PingIntervalMustBeAtLeast0Seconds"))
			.max(3600, msg("validation.http2PingIntervalMustBeAtMost3600Seconds"))
			.optional(),
		allow_private_network: z.boolean().optional(),
	})
	.refine((d) => d.retry_backoff_initial <= d.retry_backoff_max, {
		error: () => i18n.t("validation.initialBackoffMustBeLessThanOrEqualToMax"),
		path: ["retry_backoff_initial"],
	});

// Concurrency and buffer size schema
export const concurrencyAndBufferSizeSchema = z.object({
	concurrency: z
		.number()
		.min(1, msg("validation.concurrencyMustBeGreaterThan0"))
		.max(100, msg("validation.concurrencyMustBeLessThanOrEqualTo100")),
	buffer_size: z
		.number()
		.min(1, msg("validation.bufferSizeMustBeGreaterThan0"))
		.max(1000, msg("validation.bufferSizeMustBeLessThanOrEqualTo1000")),
});

// Proxy type schema
export const proxyTypeSchema = z.enum(["none", "http", "socks5", "environment"]);

// Proxy config schema
export const proxyConfigSchema = z
	.object({
		type: proxyTypeSchema,
		url: secretVarSchema.optional(),
		username: secretVarSchema.optional(),
		password: secretVarSchema.optional(),
		ca_cert_pem: secretVarSchema.optional(),
	})
	.refine(
		(data) =>
			!(data.type === "http" || data.type === "socks5") ||
			data.url?.type === "env" ||
			data.url?.type === "vault" ||
			(data.url?.value && data.url.value.trim().length > 0),
		{
			error: () => i18n.t("validation.proxyUrlIsRequiredWhenUsingHttpOrSocks5Proxy"),
			path: ["url"],
		},
	)
	.refine(
		(data) => {
			if ((data.type === "http" || data.type === "socks5") && data.url?.value?.trim()) {
				if (isRedacted(data.url.value)) {
					return true;
				}
				try {
					new URL(data.url.value);
					return true;
				} catch {
					return false;
				}
			}
			return true;
		},
		{
			error: () => i18n.t("validation.mustBeAValidUrlEGHttpProxyExample"),
			path: ["url"],
		},
	);

// Proxy form schema - more lenient for form inputs with conditional validation
export const proxyFormConfigSchema = z
	.object({
		type: proxyTypeSchema,
		url: secretVarSchema.optional(),
		username: secretVarSchema.optional(),
		password: secretVarSchema.optional(),
		ca_cert_pem: secretVarSchema.optional(),
	})
	.refine(
		(data) => {
			if (data.type === "none") {
				return true;
			}
			// URL is required when proxy type is http or socks5
			if (data.type === "http" || data.type === "socks5") {
				// Env-backed URLs may have empty resolved value before env resolution.
				if (!!(data.url?.type && data.url?.type !== "plain_text") || data.url?.ref) return true;
				// Literal URLs must be non-empty.
				if (!data.url?.value || data.url.value.trim().length === 0) return false;
			}
			return true;
		},
		{
			error: () => i18n.t("validation.proxyUrlIsRequiredWhenUsingHttpOrSocks5Proxy"),
			path: ["url"],
		},
	)
	.refine(
		(data) => {
			// URL must be valid format when provided and proxy type requires it
			if ((data.type === "http" || data.type === "socks5") && data.url?.value && data.url.value.trim().length > 0) {
				if (isRedacted(data.url.value)) {
					return true;
				}
				try {
					new URL(data.url.value);
					return true;
				} catch {
					return false;
				}
			}
			return true;
		},
		{
			error: () => i18n.t("validation.mustBeAValidUrlEGHttpProxyExample"),
			path: ["url"],
		},
	);

// OpenAI Config tab
export const openaiConfigFormSchema = z.object({
	disable_store: z.boolean(),
});

export type OpenAIConfigFormSchema = z.infer<typeof openaiConfigFormSchema>;

// Prompt cache tab
export const cacheControlInjectionPointSchema = z
	.object({
		location: z.literal("message"),
		role: z.enum(["system", "developer", "user", "assistant"]).optional(),
		index: z.number().int().optional(),
	})
	.refine((p) => p.role !== undefined || p.index !== undefined, {
		error: () => i18n.t("validation.setARoleAnIndexOrBothAPointWith"),
	});

export const promptCacheFormSchema = z.object({
	auto_inject: z.boolean(),
	ttl: z.string().optional(),
	cache_control_injection_points: z.array(cacheControlInjectionPointSchema).optional(),
});

export type PromptCacheFormSchema = z.infer<typeof promptCacheFormSchema>;

// INJECTED_TOOL_NAME_PATTERN mirrors config.schema.json: the function name every
// supported provider accepts.
export const INJECTED_TOOL_NAME_PATTERN = /^[a-zA-Z0-9_-]{1,64}$/;

// The saved injected_tools list, as the provider API returns and accepts it.
export const injectedToolsConfigSchema = z.array(
	z.object({
		name: z.string().regex(INJECTED_TOOL_NAME_PATTERN, msg("validation.use164LettersDigitsOr")),
		mcp_client_name: z.string().min(1, msg("validation.pickAnMcpServer")),
		tool_name: z.string().min(1, msg("validation.pickATool")),
	}),
);

// One row of the provider Tools tab. mcp_client_id drives the server picker; only the
// name, client name and tool name are saved. A row is savable only once its server's
// name has resolved and a tool is picked, so Save never writes a half-filled row.
export const injectedToolRowSchema = z.object({
	name: z.string().regex(INJECTED_TOOL_NAME_PATTERN, msg("validation.use164LettersDigitsOr")),
	mcp_client_id: z.string().min(1, msg("validation.pickAnMcpServer")),
	mcp_client_name: z.string().min(1, msg("validation.waitingForTheMcpServerToLoad")),
	tool_name: z.string().min(1, msg("validation.pickATool")),
});

// The name is what the model calls and what decides which client tool a row replaces,
// so it must be unique. The same MCP tool twice would offer the model one tool under two
// names. The server rejects both; these flag them on the row instead.
export const injectedToolsFormSchema = z
	.object({
		tools: z.array(injectedToolRowSchema),
	})
	.superRefine((data, ctx) => {
		const names = new Map<string, number>();
		const refs = new Map<string, number>();
		data.tools.forEach((tool, index) => {
			if (tool.name !== "") {
				if (names.has(tool.name)) {
					ctx.addIssue({ code: "custom", path: ["tools", index, "name"], message: i18n.t("validation.anotherToolAlreadyUsesThisName") });
				} else {
					names.set(tool.name, index);
				}
			}
			if (tool.mcp_client_name !== "" && tool.tool_name !== "") {
				const ref = `${tool.mcp_client_name}\u0000${tool.tool_name}`;
				if (refs.has(ref)) {
					ctx.addIssue({ code: "custom", path: ["tools", index, "tool_name"], message: i18n.t("validation.thisMcpToolIsAlreadyInjected") });
				} else {
					refs.set(ref, index);
				}
			}
		});
	});

export type InjectedToolRowSchema = z.infer<typeof injectedToolRowSchema>;
export type InjectedToolsFormSchema = z.infer<typeof injectedToolsFormSchema>;

// PASSTHROUGH_METHODS are the HTTP methods a passthrough route rule can name.
export const PASSTHROUGH_METHODS = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"] as const;
export type PassthroughMethod = (typeof PASSTHROUGH_METHODS)[number];

export function isPassthroughMethod(method: string): boolean {
	return (PASSTHROUGH_METHODS as readonly string[]).includes(method);
}

// passthroughPathIssue mirrors the server's check on a rule path and returns the first
// problem, or undefined when the path is valid.
export function passthroughPathIssue(path: string): string | undefined {
	if (path === "") return i18n.t("providers.passthrough.validation.enterPath", { ns: "models" });
	if (!path.startsWith("/")) return i18n.t("providers.passthrough.validation.mustStartWithSlash", { ns: "models" });
	if (/[?#%\\[\]]/.test(path)) return i18n.t("providers.passthrough.validation.forbiddenChars", { ns: "models" });
	if (path === "/") return undefined;
	const segments = path.slice(1).split("/");
	for (let i = 0; i < segments.length; i++) {
		const segment = segments[i];
		if (segment === "" || segment === "." || segment === "..")
			return i18n.t("providers.passthrough.validation.emptySegments", { ns: "models" });
		if (segment.includes("**") && (segment !== "**" || i !== segments.length - 1))
			return i18n.t("providers.passthrough.validation.doubleStarLast", { ns: "models" });
	}
	return undefined;
}

// One saved passthrough rule: a path pattern with optional methods.
export const passthroughRouteRuleSchema = z
	.object({
		methods: z.array(z.string()).optional(),
		path: z.string().optional(),
	})
	.superRefine((rule, ctx) => {
		rule.methods?.forEach((method, index) => {
			if (!isPassthroughMethod(method)) {
				ctx.addIssue({
					code: "custom",
					path: ["methods", index],
					message: i18n.t("providers.passthrough.validation.unsupportedMethod", { ns: "models", method }),
				});
			}
		});
		const issue = passthroughPathIssue(rule.path ?? "");
		if (issue) ctx.addIssue({ code: "custom", path: ["path"], message: issue });
	});

// The saved passthrough policy, as the provider API returns and accepts it.
export const passthroughPolicySchema = z.object({
	allowed_routes: z.array(passthroughRouteRuleSchema),
});

// One row of the provider Passthrough tab's rule editor.
export const passthroughRuleRowSchema = z.object({
	methods: z.array(z.enum(PASSTHROUGH_METHODS)),
	path: z.string(),
});

// The Passthrough tab. Rules are checked only in custom mode; the other modes ignore them.
export const passthroughFormSchema = z
	.object({
		mode: z.enum(["all", "custom", "off"]),
		rules: z.array(passthroughRuleRowSchema),
	})
	.superRefine((data, ctx) => {
		if (data.mode !== "custom") return;
		if (data.rules.length === 0) {
			ctx.addIssue({ code: "custom", path: ["rules"], message: i18n.t("providers.passthrough.validation.addRule", { ns: "models" }) });
			return;
		}
		data.rules.forEach((rule, index) => {
			const issue = passthroughPathIssue(rule.path);
			if (issue) ctx.addIssue({ code: "custom", path: ["rules", index, "path"], message: issue });
		});
	});

export type PassthroughRuleRowSchema = z.infer<typeof passthroughRuleRowSchema>;
export type PassthroughFormSchema = z.infer<typeof passthroughFormSchema>;

// Allowed requests schema
export const allowedRequestsSchema = z.object({
	text_completion: z.boolean(),
	text_completion_stream: z.boolean(),
	chat_completion: z.boolean(),
	chat_completion_stream: z.boolean(),
	responses: z.boolean(),
	responses_stream: z.boolean(),
	responses_retrieve: z.boolean().optional(),
	responses_delete: z.boolean().optional(),
	responses_cancel: z.boolean().optional(),
	responses_input_items: z.boolean().optional(),
	embedding: z.boolean(),
	speech: z.boolean(),
	speech_stream: z.boolean(),
	transcription: z.boolean(),
	transcription_stream: z.boolean(),
	image_generation: z.boolean(),
	image_generation_stream: z.boolean(),
	image_edit: z.boolean(),
	image_edit_stream: z.boolean(),
	image_variation: z.boolean(),
	ocr: z.boolean().optional(),
	ocr_stream: z.boolean().optional(),
	rerank: z.boolean(),
	decisions: z.boolean().optional(),
	video_generation: z.boolean(),
	video_edit: z.boolean(),
	video_retrieve: z.boolean(),
	video_download: z.boolean(),
	video_delete: z.boolean(),
	video_list: z.boolean(),
	video_remix: z.boolean(),
	passthrough: z.boolean().optional(),
	passthrough_stream: z.boolean().optional(),
	count_tokens: z.boolean(),
	list_models: z.boolean(),
	model_retrieve: z.boolean().optional(),
	websocket_responses: z.boolean(),
	realtime: z.boolean(),
	live: z.boolean().optional(),
});

// Custom provider config schema
export const customProviderConfigSchema = z
	.object({
		base_provider_type: knownProviderSchema,
		is_key_less: z.boolean().optional(),
		does_not_send_done_marker: z.boolean().optional(),
		wait_for_usage: z.boolean().optional(),
		allowed_requests: allowedRequestsSchema.optional(),
		request_path_overrides: z.record(z.string(), z.string().optional()).optional(),
	})
	.refine(
		(data) => {
			if (data.base_provider_type === "bedrock") {
				return !data.is_key_less;
			}
			return true;
		},
		{
			error: () => i18n.t("validation.isKeylessIsNotAllowedForBedrock"),
			path: ["is_key_less"],
		},
	);

// Form-specific custom provider config schema
export const formCustomProviderConfigSchema = z
	.object({
		base_provider_type: z.string().min(1, msg("validation.baseProviderTypeIsRequired")),
		is_key_less: z.boolean().optional(),
		does_not_send_done_marker: z.boolean().optional(),
		wait_for_usage: z.boolean().optional(),
		allowed_requests: allowedRequestsSchema.optional(),
		request_path_overrides: z.record(z.string(), z.string().optional()).optional(),
	})
	.refine(
		(data) => {
			if (data.base_provider_type === "bedrock") {
				return !data.is_key_less;
			}
			return true;
		},
		{
			error: () => i18n.t("validation.isKeylessIsNotAllowedForBedrock"),
			path: ["is_key_less"],
		},
	);

// Full model provider config schema
export const modelProviderConfigSchema = z.object({
	keys: z.array(modelProviderKeySchema).min(1, msg("validation.atLeastOneKeyIsRequired")),
	network_config: networkConfigSchema.optional(),
	concurrency_and_buffer_size: concurrencyAndBufferSizeSchema.optional(),
	proxy_config: proxyConfigSchema.optional(),
	send_back_raw_request: z.boolean().optional(),
	send_back_raw_response: z.boolean().optional(),
	store_raw_request_response: z.boolean().optional(),
	ignore_provider_cost: z.boolean().optional(),
	raw_request_response_mode: z.enum(["all", "errors_only"]).optional(),
	custom_provider_config: customProviderConfigSchema.optional(),
});

// Model provider schema
export const modelProviderSchema = modelProviderConfigSchema.extend({
	name: modelProviderNameSchema,
});

// Form-specific model provider config schema
export const formModelProviderConfigSchema = z.object({
	keys: z.array(modelProviderKeySchema).min(1, msg("validation.atLeastOneKeyIsRequired")),
	network_config: networkConfigSchema.optional(),
	concurrency_and_buffer_size: concurrencyAndBufferSizeSchema.optional(),
	proxy_config: proxyConfigSchema.optional(),
	send_back_raw_request: z.boolean().optional(),
	send_back_raw_response: z.boolean().optional(),
	store_raw_request_response: z.boolean().optional(),
	ignore_provider_cost: z.boolean().optional(),
	raw_request_response_mode: z.enum(["all", "errors_only"]).optional(),
	custom_provider_config: formCustomProviderConfigSchema.optional(),
});

// Flexible model provider schema for form data - allows any string for name
export const formModelProviderSchema = formModelProviderConfigSchema.extend({
	name: z.string().min(1, msg("validation.providerNameIsRequired")),
});

// Add provider request schema
export const addProviderRequestSchema = z.object({
	provider: modelProviderNameSchema,
	keys: z.array(modelProviderKeySchema).min(1, msg("validation.atLeastOneKeyIsRequired")),
	network_config: networkConfigSchema.optional(),
	concurrency_and_buffer_size: concurrencyAndBufferSizeSchema.optional(),
	proxy_config: proxyConfigSchema.optional(),
	send_back_raw_request: z.boolean().optional(),
	send_back_raw_response: z.boolean().optional(),
	store_raw_request_response: z.boolean().optional(),
	ignore_provider_cost: z.boolean().optional(),
	raw_request_response_mode: z.enum(["all", "errors_only"]).optional(),
	custom_provider_config: customProviderConfigSchema.optional(),
	openai_config: openaiConfigFormSchema.optional(),
	prompt_cache: promptCacheFormSchema.optional(),
	injected_tools: injectedToolsConfigSchema.nullable().optional(),
	passthrough: passthroughPolicySchema.nullable().optional(),
});

// Update provider request schema
export const updateProviderRequestSchema = z.object({
	keys: z.array(modelProviderKeySchema).min(1, msg("validation.atLeastOneKeyIsRequired")),
	network_config: networkConfigSchema,
	concurrency_and_buffer_size: concurrencyAndBufferSizeSchema,
	proxy_config: proxyConfigSchema,
	send_back_raw_request: z.boolean().optional(),
	send_back_raw_response: z.boolean().optional(),
	store_raw_request_response: z.boolean().optional(),
	ignore_provider_cost: z.boolean().optional(),
	raw_request_response_mode: z.enum(["all", "errors_only"]).optional(),
	custom_provider_config: customProviderConfigSchema.optional(),
	openai_config: openaiConfigFormSchema.optional(),
	prompt_cache: promptCacheFormSchema.optional(),
	injected_tools: injectedToolsConfigSchema.nullable().optional(),
	passthrough: passthroughPolicySchema.nullable().optional(),
});

// Cache config schema
const baseCacheConfigSchema = z.object({
	ttl: z.number().int().min(1).default(3600),
	threshold: z.number().min(0).max(1).default(0.8),
	conversation_history_threshold: z.number().int().min(0).optional(),
	exclude_system_prompt: z.boolean().optional(),
	cache_by_model: z.boolean().default(false),
	cache_by_provider: z.boolean().default(false),
	disable_identity_scoping: z.boolean().optional(),
	vector_store_namespace: z.string().min(1).optional(),
	default_cache_key: z.string().min(1).optional(),
	created_at: z.string().optional(),
	updated_at: z.string().optional(),
});

const directCacheConfigSchema = baseCacheConfigSchema
	.extend({
		dimension: z.literal(1),
		keys: z.array(modelProviderKeySchema).optional(),
	})
	.strict();

const providerBackedCacheConfigSchema = baseCacheConfigSchema
	.extend({
		provider: modelProviderNameSchema,
		keys: z.array(modelProviderKeySchema).optional(),
		embedding_model: z.string().min(1, msg("validation.embeddingModelIsRequired")),
		dimension: z.number().int().min(2, msg("validation.dimensionMustBeGreaterThan1ForProviderBackedSemantic")),
	})
	.strict();

export const cacheConfigSchema = z.union([directCacheConfigSchema, providerBackedCacheConfigSchema]);

// Core config schema
// Mirrors configstore.MaxPublicURLLength: bifrost_url is stored in a varchar(512) column.
export const MAX_PUBLIC_URL_LENGTH = 512;
// Mirrors configstore.MaxOpenAPIURLLength.
export const MAX_OPENAPI_URL_LENGTH = 2048;

// Go measures these limits with len(), in UTF-8 bytes, not UTF-16 code units.
const utf8Length = (value: string) => new TextEncoder().encode(value).length;

// The browser's URL parser normalizes what Go's url.Parse refuses (it drops tabs and
// newlines, empty userinfo, missing or extra slashes after the scheme, and treats "\"
// as "/"), so the raw text is checked first. urlAuthority returns the authority as
// written, or null when the value has no "scheme://" or contains a control character.
function urlAuthority(value: string): string | null {
	if (/[\x00-\x1f\x7f]/.test(value)) return null;
	const match = /^[a-z][a-z0-9+.-]*:\/\/([^/?#]*)/i.exec(value);
	return match ? match[1] : null;
}

// publicBaseUrlError mirrors configstore.ValidatePublicBaseURL: empty, or an absolute
// http(s) URL without userinfo, a query or a fragment. The server checks the value as
// sent, so surrounding whitespace is an error here too (the URL parser would drop it).
export function publicBaseUrlError(value: string): string | null {
	if (value === "") return null;
	if (utf8Length(value) > MAX_PUBLIC_URL_LENGTH) return i18n.t("validation.maxChars", { maximum: String(MAX_PUBLIC_URL_LENGTH) });
	const authority = urlAuthority(value);
	if (authority === null || authority === "" || authority.includes("\\")) return i18n.t("validation.mustBeAValidHttpOrHttpsUrl");
	let parsed: URL;
	try {
		parsed = new URL(value);
	} catch {
		return i18n.t("validation.mustBeAValidHttpOrHttpsUrl");
	}
	if ((parsed.protocol !== "http:" && parsed.protocol !== "https:") || !parsed.hostname) {
		return i18n.t("validation.mustBeAValidHttpOrHttpsUrl");
	}
	// Go keeps an empty userinfo ("https://@host"), which the browser drops.
	if (authority.includes("@") || value.includes("?") || value.includes("#")) {
		return i18n.t("validation.publicUrlNoUserinfoQueryOrFragment");
	}
	return null;
}

// openAPIUrlError mirrors configstore.ValidateOpenAPIURL: empty (the build's default
// spec), an absolute http(s) URL, or a relative path that stays inside the app directory.
export function openAPIUrlError(raw: string): string | null {
	const value = raw.trim();
	if (value === "") return null;
	if (utf8Length(value) > MAX_OPENAPI_URL_LENGTH) return i18n.t("validation.maxChars", { maximum: String(MAX_OPENAPI_URL_LENGTH) });
	if (value.startsWith("http://") || value.startsWith("https://")) {
		// Go takes the host after any userinfo, so "https://@host" is fine but "https:///x" is not.
		const authority = urlAuthority(value);
		const host = authority?.slice(authority.lastIndexOf("@") + 1);
		if (host && !host.includes("\\")) {
			try {
				if (new URL(value).hostname) return null;
			} catch {
				// falls through to the error below
			}
		}
		return i18n.t("validation.openapiUrlMustBeHttpUrlOrRelativePath");
	}
	if (value.includes("://")) return i18n.t("validation.openapiUrlMustBeHttpUrlOrRelativePath");
	if (value.startsWith("/")) return i18n.t("validation.openapiUrlMustStayInAppDir");
	// filepath.Clean, then refuse a path whose first segment is "..".
	let depth = 0;
	for (const segment of value.split("/")) {
		if (segment === "" || segment === ".") continue;
		if (segment === "..") {
			if (depth === 0) return i18n.t("validation.openapiUrlMustStayInAppDir");
			depth--;
		} else {
			depth++;
		}
	}
	return null;
}

// bifrost_url as the client settings form edits it. An env or vault reference resolves
// on the server, so only a literal value is checked here.
export const bifrostUrlSchema = secretVarSchema.superRefine((secret, ctx) => {
	if (secret.ref?.trim() || secret.type === "env" || secret.type === "vault") return;
	const error = publicBaseUrlError(secret.value ?? "");
	if (error) ctx.addIssue({ code: "custom", message: error });
});

// framework_config.openapi_url as the client settings form edits it.
export const openAPIUrlSchema = z.string().superRefine((value, ctx) => {
	const error = openAPIUrlError(value);
	if (error) ctx.addIssue({ code: "custom", message: error });
});

const safeguardModelSchema = z.object({
	provider: z.string().regex(/^[^/\s]+$/),
	model: z.string().regex(/^\S+$/),
});

export const coreConfigSchema = z.object({
	drop_excess_requests: z.boolean().default(false),
	initial_pool_size: z.number().min(1).default(10),
	prometheus_labels: z.array(z.string()).default([]),
	enable_logging: z.boolean().default(true),
	disable_content_logging: z.boolean().default(false),
	enforce_auth_on_inference: z.boolean().default(true),
	hide_deleted_virtual_keys_in_filters: z.boolean().default(false),
	delete_expired_virtual_keys: z.boolean().default(false),
	enforce_vk_object_ownership: z.boolean().default(true),
	skip_access_profile_user_virtual_key_creation: z.boolean().default(false),
	skip_access_profile_user_virtual_key_deletion: z.boolean().default(false),
	entity_access_profile_mode: z.enum(["union", "intersect"]).default("union"),
	safeguards_classifier: z.object({ classifier: safeguardModelSchema, reviewer: safeguardModelSchema }).nullish(),
	extra_fields_placement: z.enum(["body", "headers"]).default("body"),
	hidden_request_types: z.array(z.string()).default([]),
	allowed_origins: z.array(z.string()).default(["*"]),
	max_request_body_size_mb: z.number().min(1).default(100),
	mcp_agent_depth: z.number().min(1).default(10),
	mcp_tool_execution_timeout: z.number().min(1).default(30),
	mcp_code_mode_binding_level: z.enum(["server", "tool"]).default("server"),
	mcp_disable_auto_tool_inject: z.boolean().default(false),
	mcp_max_instructions_per_client: z.number().int().min(0).default(0),
	mcp_max_instructions_total: z.number().int().min(0).default(0),
	mcp_openapi_max_spec_mb: z.number().int().min(0).max(256).default(0),
	bifrost_url: bifrostUrlSchema.optional(),
	bifrost_mcp_allow_writes: z.boolean().optional(),
	mcp_code_mode_limits: z
		.object({
			max_source_bytes: z.number().int().min(0).optional(),
			max_steps: z.number().int().min(0).optional(),
			max_memory_bytes: z.number().int().min(0).optional(),
			max_log_bytes: z.number().int().min(0).optional(),
			max_tool_calls: z.number().int().min(0).optional(),
			max_value_bytes: z
				.number()
				.int()
				.refine((v) => v === 0 || v >= 1024, { error: () => i18n.t("validation.maxValueBytesMustBe0OrAtLeast1024") })
				.optional(),
			max_nesting_depth: z.number().int().min(0).max(1000).optional(),
		})
		.optional(),
	mcp_enable_temp_token_auth: z.boolean().default(false),
	mcp_oauth_private_allowlist: z.array(z.string()).optional(),
	a2a_private_allowlist: z.array(z.string()).optional(),
	skills_external_client_url: secretVarSchema.optional(),
	object_storage_tags: z
		.record(z.string(), z.array(z.object({ key: z.string(), field: z.string().optional(), value: secretVarSchema.optional() })))
		.optional(),
});

// Bifrost config schema
export const bifrostConfigSchema = z.object({
	client_config: coreConfigSchema,
	is_db_connected: z.boolean(),
	is_cache_connected: z.boolean(),
	is_logs_connected: z.boolean(),
	is_git_available: z.boolean().optional().default(false),
	skills_marketplace_base_url: z.string().optional(),
});

// Network and proxy form schema - combined for the NetworkFormFragment
export const networkAndProxyFormSchema = z.object({
	network_config: networkFormConfigSchema.optional(),
	proxy_config: proxyFormConfigSchema.optional(),
});

// Proxy-only form schema for the ProxyFormFragment
export const proxyOnlyFormSchema = z.object({
	proxy_config: proxyFormConfigSchema.optional(),
});

// Network-only form schema for the NetworkFormFragment
export const networkOnlyFormSchema = z.object({
	network_config: networkFormConfigSchema.optional(),
});

// Performance form schema for the PerformanceFormFragment (concurrency/buffer only; raw request/response are in Debugging tab)
export const performanceFormSchema = z.object({
	concurrency_and_buffer_size: z
		.object({
			concurrency: z
				.number({ error: () => i18n.t("validation.concurrencyMustBeANumber") })
				.min(1, msg("validation.concurrencyMustBeGreaterThan0"))
				.max(100000, msg("validation.concurrencyMustBeLessThan100000")),
			buffer_size: z
				.number({ error: () => i18n.t("validation.bufferSizeMustBeANumber") })
				.min(1, msg("validation.bufferSizeMustBeGreaterThan0"))
				.max(100000, msg("validation.bufferSizeMustBeLessThan100000")),
		})
		.refine((data) => data.concurrency <= data.buffer_size, {
			error: () => i18n.t("validation.concurrencyMustBeLessThanOrEqualToBufferSize"),
			path: ["concurrency"],
		}),
});

// Debugging tab (raw request/response toggles)
export const debuggingFormSchema = z.object({
	send_back_raw_request: z.boolean(),
	send_back_raw_response: z.boolean(),
	store_raw_request_response: z.boolean(),
	raw_request_response_mode: z.enum(["all", "errors_only"]),
});

export type DebuggingFormSchema = z.infer<typeof debuggingFormSchema>;

// Pricing tab (provider-reported cost handling)
export const pricingFormSchema = z.object({
	ignore_provider_cost: z.boolean(),
});

export type PricingFormSchema = z.infer<typeof pricingFormSchema>;

// Beta Headers tab
export const betaHeadersFormSchema = z.object({
	beta_header_overrides: z.record(z.string(), z.boolean()).optional(),
});

export type BetaHeadersFormSchema = z.infer<typeof betaHeadersFormSchema>;

// OTEL Configuration Schema
export const otelConfigSchema = z
	.object({
		// Per-profile enable toggle. A disabled profile exports nothing and is not validated.
		enabled: z.boolean().default(true),
		// Trace export toggle. When false the profile is metrics-only; collector_url isn't required.
		traces_enabled: z.boolean().default(true),
		service_name: z.string().optional(),
		collector_url: secretVarSchema.default({ value: "" }),
		trace_type: z
			.enum(["genai_extension", "vercel", "open_inference"], {
				error: () => i18n.t("validation.pleaseSelectATraceType"),
			})
			.default("genai_extension"),
		// Common headers go to both endpoints; per-signal headers override on collision.
		headers: z.record(z.string(), secretVarSchema).optional(),
		trace_headers: z.record(z.string(), secretVarSchema).optional(),
		metrics_headers: z.record(z.string(), secretVarSchema).optional(),
		protocol: z
			.enum(["http", "grpc"], {
				error: () => i18n.t("validation.pleaseSelectAProtocol"),
			})
			.default("http"),
		// TLS configuration
		tls_ca_cert: z.string().optional(),
		insecure: z.boolean().default(true),
		// Bounds a single trace export. gRPC exports have no other timeout, so an
		// endpoint that accepts the connection but never replies would otherwise block
		// an export goroutine indefinitely.
		export_timeout: z.number().int().min(1).max(60).default(5),
		// Metrics push configuration
		metrics_enabled: z.boolean().default(false),
		// Export per-component Bifrost overhead latency as a histogram.
		overhead_breakdown_enabled: z.boolean().default(false),
		virtual_key_labels_enabled: z.boolean().default(false),
		user_labels_enabled: z.boolean().default(false),
		metrics_endpoint: secretVarSchema.optional(),
		metrics_push_interval: z.number().int().min(1).max(300).default(15),
		// Extra metric labels, resolved per request from x-bf-dim-* or a plugin-set value.
		custom_labels: z.array(z.string()).default([]),
		request_headers: z.array(z.string()).default([]),
		disable_content_logging: z.boolean().default(false),
		apply_trace_dimensions_to_child_spans: z.boolean().default(false),
		export_raw_payloads: z.boolean().default(false),
		group_traces_by_session: z.boolean().default(false),
		disable_root_span_content: z.boolean().default(false),
	})
	.superRefine((data, ctx) => {
		// A disabled profile is not sent anywhere, so skip all validation for it.
		if (data.enabled === false) return;

		const protocol = data.protocol;
		const hostPortRegex = /^(?!https?:\/\/)([a-zA-Z0-9.-]+|\[[0-9a-fA-F:]+\]|\d{1,3}(?:\.\d{1,3}){3}):(\d{1,5})$/;

		// Helper to validate URL format
		const validateHttpUrl = (url: string, path: string[]) => {
			try {
				const u = new URL(url);
				if (!(u.protocol === "http:" || u.protocol === "https:")) {
					ctx.addIssue({
						code: "custom",
						path,
						message: i18n.t("validation.mustBeAValidHttpOrHttpsUrl"),
					});
					return false;
				}
				return true;
			} catch {
				ctx.addIssue({
					code: "custom",
					path,
					message: i18n.t("validation.mustBeAValidHttpOrHttpsUrl"),
				});
				return false;
			}
		};

		// Helper to validate host:port format
		const validateHostPort = (value: string, path: string[], example: string) => {
			const match = value.match(hostPortRegex);
			if (!match) {
				ctx.addIssue({
					code: "custom",
					path,
					message: i18n.t("validation.grpcHostPortFormat", { example }),
				});
				return false;
			}
			const port = Number(match[2]);
			if (!(port >= 1 && port <= 65535)) {
				ctx.addIssue({
					code: "custom",
					path,
					message: i18n.t("validation.portMustBeBetween1And65535"),
				});
				return false;
			}
			return true;
		};

		// collector_url is required and validated only when traces are enabled.
		if (data.traces_enabled) {
			if (!isSecretVarSet(data.collector_url)) {
				ctx.addIssue({
					code: "custom",
					path: ["collector_url"],
					message: i18n.t("validation.collectorAddressIsRequired"),
				});
			}

			// Validate collector_url format — skip format check for env var references
			const collectorUrl = (data.collector_url?.value || "").trim();
			if (collectorUrl && (data.collector_url?.type === "plain_text" || !data.collector_url?.type) && protocol === "http") {
				validateHttpUrl(collectorUrl, ["collector_url"]);
			} else if (collectorUrl && (data.collector_url?.type === "plain_text" || !data.collector_url?.type) && protocol === "grpc") {
				validateHostPort(collectorUrl, ["collector_url"], "otel-collector:4317");
			}
		}

		// Validate metrics_endpoint when metrics_enabled is true
		if (data.metrics_enabled) {
			const metricsEndpoint = (data.metrics_endpoint?.value || "").trim();
			if (!isSecretVarSet(data.metrics_endpoint)) {
				ctx.addIssue({
					code: "custom",
					path: ["metrics_endpoint"],
					message: i18n.t("validation.metricsEndpointIsRequiredWhenMetricsPushIsEnabled"),
				});
			} else if (metricsEndpoint && (data.metrics_endpoint?.type === "plain_text" || !data.metrics_endpoint?.type) && protocol === "http") {
				validateHttpUrl(metricsEndpoint, ["metrics_endpoint"]);
			} else if (metricsEndpoint && (data.metrics_endpoint?.type === "plain_text" || !data.metrics_endpoint?.type) && protocol === "grpc") {
				validateHostPort(metricsEndpoint, ["metrics_endpoint"], "otel-collector:4317");
			}
		}
	});

// OTEL form schema for the OtelFormFragment. The plugin itself is gated by `enabled`;
// it carries one or more export profiles, each independently enable-able.
export const otelFormSchema = z.object({
	enabled: z.boolean().default(true),
	profiles: z.array(otelConfigSchema).min(1, msg("validation.atLeastOneProfileIsRequired")),
});

// Maxim Configuration Schema
export const maximConfigSchema = z.object({
	api_key: z.string().default(""),
	log_repo_id: z.string().optional(),
	request_headers: z.array(z.string()).default([]),
});

// Maxim form schema for the MaximFormFragment
export const maximFormSchema = z
	.object({
		enabled: z.boolean().default(true),
		maxim_config: maximConfigSchema,
	})
	.superRefine((data, ctx) => {
		if (data.enabled) {
			const apiKey = (data.maxim_config.api_key || "").trim();
			if (!apiKey) {
				ctx.addIssue({
					code: "custom",
					path: ["maxim_config", "api_key"],
					message: i18n.t("validation.apiKeyIsRequired2"),
				});
			} else if (!apiKey.startsWith("sk_mx_")) {
				ctx.addIssue({
					code: "custom",
					path: ["maxim_config", "api_key"],
					message: i18n.t("validation.apiKeyMustStartWithSkMx"),
				});
			}
		}
	});

// Prometheus Push Gateway Configuration Schema
export const prometheusConfigSchema = z
	.object({
		push_gateway_url: secretVarSchema.optional(),
		job_name: z.string().default("bifrost"),
		instance_id: z.string().optional(),
		push_interval: z.number().min(1).max(300).default(15),
		basic_auth_username: secretVarSchema.optional(),
		basic_auth_password: secretVarSchema.optional(),
	})
	.superRefine((data, ctx) => {
		// Validate push_gateway_url format — skip for env var references
		const url = (data.push_gateway_url?.value || "").trim();
		if (url && (data.push_gateway_url?.type === "plain_text" || !data.push_gateway_url?.type)) {
			try {
				const u = new URL(url);
				if (!(u.protocol === "http:" || u.protocol === "https:")) {
					ctx.addIssue({
						code: "custom",
						path: ["push_gateway_url"],
						message: i18n.t("validation.mustBeAValidHttpOrHttpsUrl"),
					});
				}
			} catch {
				ctx.addIssue({
					code: "custom",
					path: ["push_gateway_url"],
					message: i18n.t("validation.mustBeAValidUrlEGHttpPushgateway9091"),
				});
			}
		}

		// Validate basic auth: if one credential is provided, both must be provided
		const hasUsername = isSecretVarSet(data.basic_auth_username);
		const hasPassword = isSecretVarSet(data.basic_auth_password);
		if (hasUsername && !hasPassword) {
			ctx.addIssue({
				code: "custom",
				path: ["basic_auth_password"],
				message: i18n.t("validation.passwordIsRequiredWhenUsernameIsProvided"),
			});
		}
		if (hasPassword && !hasUsername) {
			ctx.addIssue({
				code: "custom",
				path: ["basic_auth_username"],
				message: i18n.t("validation.usernameIsRequiredWhenPasswordIsProvided"),
			});
		}
	});

// Prometheus form schema for the PrometheusFormFragment.
export const prometheusFormSchema = z
	.object({
		metrics_enabled: z.boolean().default(true),
		overhead_breakdown_enabled: z.boolean().default(false),
		user_labels_enabled: z.boolean().default(false),
		virtual_key_labels_enabled: z.boolean().default(false),
		push_gateway_enabled: z.boolean().default(false),
		prometheus_config: prometheusConfigSchema,
	})
	.superRefine((data, ctx) => {
		if (data.push_gateway_enabled) {
			const urlIsSet = isSecretVarSet(data.prometheus_config.push_gateway_url);
			if (!urlIsSet) {
				ctx.addIssue({
					code: "custom",
					path: ["prometheus_config", "push_gateway_url"],
					message: i18n.t("validation.pushGatewayUrlIsRequiredWhenThePushGatewayIs"),
				});
			}
		}
	});

const httpUrlOrEmpty = (message: ReturnType<typeof msg>) =>
	z
		.string()
		.optional()
		.refine((v) => !v?.trim() || isHttpUrl(v.trim()), message);

function isHttpUrl(value: string): boolean {
	try {
		const url = new URL(value);
		return (url.protocol === "http:" || url.protocol === "https:") && url.host !== "";
	} catch {
		return false;
	}
}

// Credential for one OpenAPI securitySchemes entry (apiKey/bearer: value; basic: username + password).
export const mcpOpenAPICredentialSchema = z.object({
	value: _secretVarBase.optional(),
	username: _secretVarBase.optional(),
	password: _secretVarBase.optional(),
});

// openapi_config as sent on create/update. Exactly one spec source (inline text or URL).
// The shape of openapi_config with no source requirement: an update is merged
// onto the stored block, so it may carry only the fields being changed.
export const mcpOpenAPIConfigBaseSchema = z.object({
	spec: z.string().optional(),
	spec_url: httpUrlOrEmpty(msg("validation.specUrlMustBeAValidHttpOrHttpsUrl")),
	base_url: httpUrlOrEmpty(msg("validation.baseUrlMustBeAValidHttpOrHttpsUrl")),
	security_credentials: z.record(z.string(), mcpOpenAPICredentialSchema).optional(),
	include_deprecated: z.boolean().optional(),
	max_response_bytes: z.number().int().min(0).optional(),
});

// openapi_config on create: a spec or spec URL is required.
export const mcpOpenAPIConfigSchema = mcpOpenAPIConfigBaseSchema.superRefine((v, ctx) => {
	const hasSpec = !!v.spec?.trim();
	const hasUrl = !!v.spec_url?.trim();
	if (!hasSpec && !hasUrl) {
		ctx.addIssue({ code: "custom", path: ["spec"], message: i18n.t("validation.pasteOrUploadASpecOrProvideASpecUrl") });
	}
});
export type MCPOpenAPIConfigSchema = z.infer<typeof mcpOpenAPIConfigSchema>;

// tokenExchangeConfigSchema validates a token_exchange block.
export const tokenExchangeConfigSchema = z
	.object({
		audience: z.string().trim().min(1, msg("validation.audienceIsRequired")),
		use_idp_credentials: z.boolean().optional(),
		client_id: secretVarSchema.optional(),
		client_secret: secretVarSchema.optional(),
		authorization_server_url: z
			.string()
			.optional()
			.refine((val) => !val || /^https?:\/\/.+$/.test(val), {
				error: () => i18n.t("validation.authorizationServerUrlMustStartWithHttpOrHttps"),
			}),
		scopes: z.array(z.string()).optional(),
		profile: z.enum(["", "id_jag"]).optional(),
		resource: z.string().optional(),
		resource_token_endpoint: z.string().optional(),
		resource_client_id: secretVarSchema.optional(),
		resource_client_secret: secretVarSchema.optional(),
		resource_client_auth_method: z.enum(["", "client_secret_basic", "client_secret_post"]).optional(),
		resource_private_key: secretVarSchema.optional(),
		resource_key_id: z.string().optional(),
		resource_signing_algorithm: z.string().optional(),
		resource_auth_mode: z.enum(["secret", "private_key"]).optional(),
		resource_assertion_audience: z.string().optional(),
	})
	// The id_jag fields are hidden for the direct profile, so they are checked only
	// with it selected: a value left behind must not block Save with no visible error.
	.superRefine((te, ctx) => {
		if (te.profile !== "id_jag") return;
		const issue = (path: string, message: string) => ctx.addIssue({ code: "custom", path: [path], message });
		if (!isSecretVarSet(te.resource_client_id)) {
			issue("resource_client_id", i18n.t("registry.form.resourceClientIdRequired", { ns: "mcp" }));
		}
		if (te.resource_token_endpoint && !isHTTPSOrLoopbackURL(te.resource_token_endpoint)) {
			issue("resource_token_endpoint", i18n.t("registry.form.resourceTokenEndpointHttps", { ns: "mcp" }));
		}
		const audience = te.resource_assertion_audience?.trim();
		if (audience && !isHTTPSOrLoopbackURL(audience)) {
			issue("resource_assertion_audience", i18n.t("registry.form.assertionAudienceHttps", { ns: "mcp" }));
		}
		if (isSecretVarSet(te.resource_client_secret) && isSecretVarSet(te.resource_private_key)) {
			issue("resource_private_key", i18n.t("registry.form.resourceBothAuth", { ns: "mcp" }));
		}
		if (hasPrivateKeySettingsWithoutKey(idjagUpstreamAuth(te))) {
			issue("resource_private_key", privateKeyRequiredMessage());
		}
		if (hasSendMethodWithoutSecret(idjagUpstreamAuth(te))) {
			issue("resource_client_secret", secretRequiredForMethodMessage());
		}
	});

// An agent's runtime token-exchange block, edited in its own form because the
// agent sheet keeps plain state. A dedicated exchange application needs its
// client ID, as MCP's create form requires.
export const agentTokenExchangeFormSchema = z
	.object({ token_exchange: tokenExchangeConfigSchema })
	.superRefine(({ token_exchange: te }, ctx) => {
		if (te.use_idp_credentials || te.profile === "id_jag" || isSecretVarSet(te.client_id)) return;
		ctx.addIssue({
			code: "custom",
			path: ["token_exchange", "client_id"],
			message: i18n.t("registry.form.exchangeClientIdRequired", { ns: "mcp" }),
		});
	});
export type AgentTokenExchangeForm = z.infer<typeof agentTokenExchangeFormSchema>;

// An agent's identity-provider client ID, trimmed: empty links no client, and a
// set value is at most 255 characters with no whitespace or control characters.
export const agentIdPClientIdSchema = z
	.string()
	.trim()
	.refine((value) => [...value].length <= 255 && !/[\p{White_Space}\p{Cc}]/u.test(value), msg("validation.agentIdPClientIdInvalid"));

// Agent per_user_oauth runtime auth: every endpoint is optional (discovered
// from the agent's card or metadata when empty); a secret needs a client ID.
export const agentPerUserOAuthFormSchema = z
	.object({
		per_user_oauth: z.object({
			authorization_server_metadata_url: httpUrlOrEmpty(msg("validation.mustBeAValidHttpOrHttpsUrl")),
			authorize_url: httpUrlOrEmpty(msg("validation.mustBeAValidHttpOrHttpsUrl")),
			token_url: httpUrlOrEmpty(msg("validation.mustBeAValidHttpOrHttpsUrl")),
			registration_url: httpUrlOrEmpty(msg("validation.mustBeAValidHttpOrHttpsUrl")),
			resource: httpUrlOrEmpty(msg("validation.mustBeAValidHttpOrHttpsUrl")),
			client_id: secretVarSchema.optional(),
			client_secret: secretVarSchema.optional(),
			use_client_metadata_document: z.boolean().optional(),
		}),
	})
	.superRefine(({ per_user_oauth: config }, ctx) => {
		// With the client metadata document, the client fields are not sent.
		if (config.use_client_metadata_document) return;
		const hasSecret = !!(config.client_secret?.value || config.client_secret?.ref);
		const hasClientID = !!(config.client_id?.value || config.client_id?.ref);
		if (!hasSecret || hasClientID) return;
		ctx.addIssue({
			code: "custom",
			path: ["per_user_oauth", "client_id"],
			message: i18n.t("agentGateway.authFields.perUserOAuthClientIdRequired", { ns: "observability" }),
		});
	});
export type AgentPerUserOAuthForm = z.infer<typeof agentPerUserOAuthFormSchema>;

// MCP Client update schema
// Mirrors the server's MaxMCPClientDescriptionLength: the description is one line of at most this many characters.
export const MCP_CLIENT_DESCRIPTION_MAX_LENGTH = 200;

// The whitespace the server trims from a description (Go's unicode.IsSpace), which differs from String.prototype.trim.
const MCP_CLIENT_DESCRIPTION_SPACE = /^[\t\n\v\f\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]$/;

/** normalizeMCPClientDescription trims a description the way the server stores it; "" stays "", which clears it. */
export function normalizeMCPClientDescription(value: string): string {
	// Scanned inward from both ends, so a long run of spaces inside the text costs one pass.
	let start = 0;
	let end = value.length;
	while (start < end && MCP_CLIENT_DESCRIPTION_SPACE.test(value[start])) start++;
	while (end > start && MCP_CLIENT_DESCRIPTION_SPACE.test(value[end - 1])) end--;
	return value.slice(start, end);
}

/** mcpClientDescriptionIssue is why the server would refuse a description, checked after the same trim, or null. */
export function mcpClientDescriptionIssue(value: string): "tooLong" | "notOneLine" | null {
	const normalized = normalizeMCPClientDescription(value);
	if ([...normalized].length > MCP_CLIENT_DESCRIPTION_MAX_LENGTH) return "tooLong";
	if (/[\p{Cc}\u2028\u2029]/u.test(normalized)) return "notOneLine";
	return null;
}

export const mcpClientUpdateSchema = z
	.object({
		is_code_mode_client: z.boolean().optional(),
		server_type_on_slug: z.enum(["inherit", "enabled", "disabled"]).optional(),
		is_ping_available: z.boolean().optional(),
		needs_session_stickiness: z.boolean().optional(),
		per_user_discovery: z.boolean().optional(),
		allow_by_default: z.boolean().optional(),
		disabled: z.boolean().optional(),
		// openapi clients only; undefined = leave the stored document alone.
		openapi_config: mcpOpenAPIConfigBaseSchema.optional(),
		name: z
			.string()
			.min(1, msg("validation.nameIsRequired"))
			.refine((val) => !val.includes("-"), {
				error: () => i18n.t("validation.clientNameCannotContainHyphens"),
			})
			.refine((val) => !val.includes(" "), {
				error: () => i18n.t("validation.clientNameCannotContainSpaces"),
			})
			.refine((val) => !/^[0-9]/.test(val), {
				error: () => i18n.t("validation.clientNameCannotStartWithANumber"),
			}),
		description: z
			.string()
			.overwrite(normalizeMCPClientDescription)
			.refine((val) => mcpClientDescriptionIssue(val) !== "tooLong", {
				error: () => i18n.t("validation.descriptionMustBe200CharactersOrFewer"),
			})
			.refine((val) => mcpClientDescriptionIssue(val) !== "notOneLine", {
				error: () => i18n.t("validation.descriptionMustBeASingleLine"),
			})
			.optional(), // "" clears it
		headers: z.record(z.string(), secretVarSchema).optional().nullable(),
		per_user_header_keys: z
			.array(z.string().trim().min(1, msg("validation.headerNameCannotBeEmpty")))
			.optional()
			.refine(
				(headers) => {
					if (!headers) return true;
					const normalized = headers.map((h) => h.trim().toLowerCase());
					return normalized.length === new Set(normalized).size;
				},
				{ error: () => i18n.t("validation.duplicateHeaderNamesAreNotAllowed") },
			),
		tools_to_execute: z
			.array(z.string())
			.optional()
			.refine(
				(tools) => {
					if (!tools || tools.length === 0) return true;
					const hasWildcard = tools.includes("*");
					return !hasWildcard || tools.length === 1;
				},
				{ error: () => i18n.t("validation.wildcardCannotBeCombinedWithOtherToolNames") },
			)
			.refine(
				(tools) => {
					if (!tools) return true;
					return tools.length === new Set(tools).size;
				},
				{ error: () => i18n.t("validation.duplicateToolNamesAreNotAllowed") },
			),
		tools_to_auto_execute: z
			.array(z.string())
			.optional()
			.refine(
				(tools) => {
					if (!tools || tools.length === 0) return true;
					const hasWildcard = tools.includes("*");
					return !hasWildcard || tools.length === 1;
				},
				{ error: () => i18n.t("validation.wildcardCannotBeCombinedWithOtherToolNames") },
			)
			.refine(
				(tools) => {
					if (!tools) return true;
					return tools.length === new Set(tools).size;
				},
				{ error: () => i18n.t("validation.duplicateToolNamesAreNotAllowed") },
			),
		prompts_to_expose: z.array(z.string()).optional(), // ["*"] = all, [] = none
		resources_to_expose: z.array(z.string()).optional(), // ["*"] = all, [] = none
		tool_pricing: z.record(z.string(), z.number().min(0, msg("validation.costMustBeNonNegative"))).optional(),
		tool_sync_interval: z.number().min(0, msg("validation.toolSyncIntervalMustBe0OrAPositiveNumber")).optional(), // 0 = use global, >0 = custom interval in minutes
		max_protocol_version: z.union([z.literal(""), z.enum(MCP_MAX_PROTOCOL_VERSIONS)]).optional(), // "" = use global
		tool_execution_timeout: z.number().int().min(0).optional(), // 0 = use global, >0 = per-server timeout in seconds
		max_instructions_length: z.number().int().min(0).optional(), // 0 = use global, >0 = per-server instruction byte cap
		allowed_extra_headers: z
			.array(z.string())
			.optional()
			.refine(
				(headers) => {
					if (!headers || headers.length === 0) return true;
					const hasWildcard = headers.includes("*");
					return !hasWildcard || headers.length === 1;
				},
				{ error: () => i18n.t("validation.wildcardCannotBeCombinedWithSpecificHeaderNames") },
			),
		oauth_config: z
			.object({
				client_id: secretVarSchema.optional(),
				client_secret: secretVarSchema.optional(),
				authorize_url: z
					.string()
					.optional()
					.refine((val) => !val || /^https?:\/\/.+$/.test(val), { error: () => i18n.t("validation.authorizeUrlMustStartWithHttpOrHttps") }),
				token_url: z
					.string()
					.optional()
					.refine((val) => !val || /^https?:\/\/.+$/.test(val), { error: () => i18n.t("validation.tokenUrlMustStartWithHttpOrHttps") }),
				registration_url: z
					.string()
					.optional()
					.refine((val) => !val || /^https?:\/\/.+$/.test(val), {
						error: () => i18n.t("validation.registrationUrlMustStartWithHttpOrHttps"),
					}),
				scopes: z.array(z.string()).optional(),
				resource: z.string().optional(),
				use_client_metadata_document: z.boolean().optional(),
			})
			.optional(),
		token_exchange: tokenExchangeConfigSchema.optional(),
		client_credentials: z
			.object({
				token_url: z.string().optional(),
				client_id: secretVarSchema.optional(),
				client_secret: secretVarSchema.optional(),
				auth_method: z.enum(["", "client_secret_basic", "client_secret_post"]).optional(),
				private_key: secretVarSchema.optional(),
				key_id: z.string().optional(),
				signing_algorithm: z.string().optional(),
				assertion_audience: z.string().optional(),
				resource: z.string().optional(),
				audience: z.string().optional(),
				auth_mode: z.enum(["secret", "private_key"]).optional(),
				scopes_text: z.string().optional(),
				omit_resource: z.boolean().optional(),
			})
			.superRefine((cc, ctx) => {
				for (const { path, message } of clientCredentialsIssues(cc)) {
					ctx.addIssue({ code: "custom", path: [path], message });
				}
			})
			.optional(),
		aws_sigv4: z
			.object({
				region: secretVarSchema.optional(),
				service: z.enum(MCP_AWS_SIGV4_SERVICES).optional(),
				role_arn: secretVarSchema.optional(),
				external_id: secretVarSchema.optional(),
				session_name: secretVarSchema.optional(),
			})
			.superRefine((cfg, ctx) => {
				for (const { path, message } of awsSigV4Issues(cfg)) {
					ctx.addIssue({ code: "custom", path: [path], message });
				}
			})
			.optional(),
		tls_config: z
			.object({
				insecure_skip_verify: z.boolean().optional(),
				ca_cert_pem: secretVarSchema.optional(),
			})
			.optional(),
	})
	.superRefine((data, ctx) => {
		// per_user_header_keys is only ever set on the form for per_user_headers
		// auth clients (undefined otherwise), so an empty array here means the
		// admin cleared every entry, not that the field doesn't apply.
		if (data.per_user_header_keys !== undefined && data.per_user_header_keys.length === 0) {
			ctx.addIssue({
				code: "custom",
				path: ["per_user_header_keys"],
				message: i18n.t("validation.declareAtLeastOneHeaderNameUsersMustSupply"),
			});
		}
	});

// Global proxy type schema
export const globalProxyTypeSchema = z.enum(["http", "socks5", "tcp"]);

// Global proxy configuration schema
export const globalProxyConfigSchema = z
	.object({
		enabled: z.boolean(),
		type: globalProxyTypeSchema,
		url: z.string(),
		username: z.string().optional(),
		password: z.string().optional(),
		ca_cert_pem: z.string().optional(),
		no_proxy: z.string().optional(),
		timeout: z.number().min(0).optional(),
		skip_tls_verify: z.boolean().optional(),
		enable_for_scim: z.boolean(),
		enable_for_inference: z.boolean(),
		enable_for_api: z.boolean(),
	})
	.refine(
		(data) => {
			// URL is required when proxy is enabled
			if (data.enabled && (!data.url || data.url.trim().length === 0)) {
				return false;
			}
			return true;
		},
		{
			error: () => i18n.t("validation.proxyUrlIsRequiredWhenProxyIsEnabled"),
			path: ["url"],
		},
	)
	.refine(
		(data) => {
			// Validate URL format when provided and enabled. A bare host:port takes the type's
			// scheme, as on the server: "10.0.0.5:1080" is not a URL on its own.
			if (data.enabled && data.url && data.url.trim().length > 0) {
				// The server trims the URL before reading it.
				const url = data.url.trim();
				try {
					// socks5 is not a special scheme, so its URLs can parse with an empty host. Parsing
					// accepts port 0, which the server refuses.
					const parsed = new URL(url.includes("://") ? url : `${data.type === "socks5" ? "socks5" : "http"}://${url}`);
					return parsed.hostname !== "" && parsed.port !== "0";
				} catch {
					return false;
				}
			}
			return true;
		},
		{
			error: () => i18n.t("validation.mustBeAValidUrlEGHttpProxyExample"),
			path: ["url"],
		},
	)
	.refine(
		(data) => {
			// The dialer follows the URL's scheme, so a SOCKS5 proxy must be named by a socks5 URL.
			// A bare host:port takes its scheme from the type, as on the server.
			if (data.enabled && data.type === "socks5" && data.url && data.url.includes("://")) {
				return /^socks5h?:\/\//i.test(data.url.trim());
			}
			return true;
		},
		{
			error: () => i18n.t("validation.socks5ProxyUrlMustStartWithSocks5Scheme"),
			path: ["url"],
		},
	)
	.refine(
		(data) => {
			// Switching the type keeps the URL, and the server refuses an http proxy named by
			// another scheme. A bare host:port takes the type's scheme.
			if (data.enabled && data.type === "http" && data.url && data.url.includes("://")) {
				return /^https?:\/\//i.test(data.url.trim());
			}
			return true;
		},
		{
			error: () => i18n.t("validation.httpProxyUrlMustStartWithHttpScheme"),
			path: ["url"],
		},
	);

// Global proxy form schema for the ProxyView
export const globalProxyFormSchema = z.object({
	proxy_config: globalProxyConfigSchema,
});

// Global header filter configuration schema
// Controls which headers with the x-bf-eh-* prefix are forwarded to LLM providers
export const globalHeaderFilterConfigSchema = z.object({
	allowlist: z.array(z.string()).optional(), // If non-empty, only these headers are allowed
	denylist: z.array(z.string()).optional(), // Headers to always block
});

// Global header filter form schema for the HeaderFilterView
export const globalHeaderFilterFormSchema = z.object({
	header_filter_config: globalHeaderFilterConfigSchema,
});

// Budget override form schema (BudgetOverrideDialog)
export const budgetOverrideFormSchema = z
	.object({
		amount: z.number(msg("validation.additionalBudgetMustBeGreaterThan0")).positive(msg("validation.additionalBudgetMustBeGreaterThan0")),
		mode: z.enum(["cycles", "forever"]),
		cycles: z.number().optional(),
	})
	.refine((data) => data.mode !== "cycles" || (data.cycles !== undefined && Number.isSafeInteger(data.cycles) && data.cycles > 0), {
		error: () => i18n.t("validation.resetCyclesMustBeAPositiveWholeNumber"),
		path: ["cycles"],
	});

// Proof of control for an auth_config change made while dashboard auth is disabled but an
// admin account exists (SecurityView). PUT /api/config refuses such a change with 403 unless
// it carries the stored admin password or the operator's setup token, so one of the two must
// be filled in; the issue lands on current_password because that is the field shown first.
// current_password is sent exactly as typed: the server compares it against the stored hash
// byte for byte and the password policy allows spaces. The setup token is trimmed, matching
// how the server reads the configured one.
export const authProofOfControlSchema = z
	.object({
		current_password: z.string(),
		setup_token: z.string().trim(),
	})
	.superRefine((data, ctx) => {
		if (!data.current_password.trim() && !data.setup_token) {
			ctx.addIssue({
				code: "custom",
				path: ["current_password"],
				message: i18n.t("security.proofRequired", { ns: "config" }),
			});
		}
	});

// Export type inference helpers
export type SecretVar = z.infer<typeof secretVarSchema>;
export type AuthProofOfControl = z.infer<typeof authProofOfControlSchema>;
export type MCPClientUpdateSchema = z.infer<typeof mcpClientUpdateSchema>;
export type ModelProviderKeySchema = z.infer<typeof modelProviderKeySchema>;
export type NetworkConfigSchema = z.infer<typeof networkConfigSchema>;
export type NetworkFormConfigSchema = z.infer<typeof networkFormConfigSchema>;
export type ProxyFormConfigSchema = z.infer<typeof proxyFormConfigSchema>;
export type NetworkAndProxyFormSchema = z.infer<typeof networkAndProxyFormSchema>;
export type ProxyOnlyFormSchema = z.infer<typeof proxyOnlyFormSchema>;
export type OtelConfigSchema = z.infer<typeof otelConfigSchema>;
export type OtelFormSchema = z.infer<typeof otelFormSchema>;
export type MaximConfigSchema = z.infer<typeof maximConfigSchema>;
export type MaximFormSchema = z.infer<typeof maximFormSchema>;
export type PrometheusConfigSchema = z.infer<typeof prometheusConfigSchema>;
export type PrometheusFormSchema = z.infer<typeof prometheusFormSchema>;
export type NetworkOnlyFormSchema = z.infer<typeof networkOnlyFormSchema>;
export type PerformanceFormSchema = z.infer<typeof performanceFormSchema>;
export type CustomProviderConfigSchema = z.infer<typeof customProviderConfigSchema>;
export type GlobalProxyConfigSchema = z.infer<typeof globalProxyConfigSchema>;
export type GlobalProxyFormSchema = z.infer<typeof globalProxyFormSchema>;
export type GlobalHeaderFilterConfigSchema = z.infer<typeof globalHeaderFilterConfigSchema>;
export type GlobalHeaderFilterFormSchema = z.infer<typeof globalHeaderFilterFormSchema>;
export type BudgetOverrideFormSchema = z.infer<typeof budgetOverrideFormSchema>;
// OSS setup lock: the operator's setup token entered on the login setup view.
export const setupTokenFormSchema = z.object({
	setup_token: z.string().trim().min(1, msg("validation.enterTheSetupTokenConfiguredForThisBifrostInstance")),
});

export type SetupTokenFormSchema = z.infer<typeof setupTokenFormSchema>;
// RSS feed added from the notification tray's Sources sheet. The server also
// fetches the URL once and rejects anything that is not an RSS or Atom feed.
export const rssFeedFormSchema = z.object({
	name: z.string().trim().min(1, msg("validation.giveTheFeedAName")).max(120, msg("validation.nameMustBe120CharactersOrFewer")),
	url: z
		.string()
		.trim()
		.min(1, msg("validation.enterTheFeedUrl"))
		.max(2048, msg("validation.urlIsTooLong"))
		.refine((value) => /^https?:\/\/[^\s/]+/i.test(value), msg("validation.urlMustStartWithHttpOrHttps")),
	// Optional logo: an image URL typed in, or the data: URI of an uploaded file.
	icon_url: z
		.string()
		.trim()
		.refine(
			(value) => value === "" || value.startsWith("data:image/") || /^https?:\/\/[^\s/]+/i.test(value),
			msg("validation.logoMustBeAnHttpSImageUrlOrAn"),
		),
});

export type RSSFeedFormSchema = z.infer<typeof rssFeedFormSchema>;

// ---------------------------------------------------------------------------
// Relays (/workspace/relays). Mirrors
// core/schemas/relay.go; the backend validates the same rules.
// ---------------------------------------------------------------------------

const endpointGjsonPath = z.string().trim().optional();

// A usage mapping: where usage is read (gjson paths) and how a call is priced. The endpoint-level
// mapping must name a path for a positive rate; a route's override may inherit it, which the backend
// checks, so routes use the base object.
export const relayUsageBaseSchema = z.object({
	model_path: endpointGjsonPath,
	model_source: z.enum(["body", "query"]).nullish(),
	input_tokens_path: endpointGjsonPath,
	output_tokens_path: endpointGjsonPath,
	total_tokens_path: endpointGjsonPath,
	cost_path: endpointGjsonPath,
	// Cleared fields hold null, not undefined: react-hook-form shows a field's loaded value again when
	// it is set to undefined, so an emptied price would snap back. null and "" are dropped on save.
	cost_per_request: z.number().min(0, msg("validation.relays.costPerRequestNegative")).nullish(),
	units_path: endpointGjsonPath,
	units_source: z.enum(["response", "request"]).nullish(),
	units_measure: z.enum(["value", "chars", "body_bytes", "body_chars"]).nullish(),
	cost_per_unit: z.number().min(0, msg("validation.relays.costPerUnitNegative")).nullish(),
	units_block_size: z.number().positive(msg("validation.relays.blockSizePositive")).nullish(),
	units_minimum: z.number().min(0, msg("validation.relays.minimumUnitsNegative")).nullish(),
});

/** A route is billable by default only for POST, so the flag is stored only when it differs. */
export function routeBillableByDefault(method: string): boolean {
	return method.toUpperCase() === "POST";
}

export type RelayUsageForm = z.infer<typeof relayUsageBaseSchema>;

type UsageRule = {
	units_path?: string | null;
	units_measure?: string | null;
	cost_per_unit?: number | null;
};

/**
 * Mirrors RelayUsageConfig.validate in core/schemas/relay.go: a positive per-unit rate needs a units
 * path unless the measure reads the whole body. On a route, the rate, path and measure it leaves
 * empty come from the relay (base), so the check runs on the merged values as the backend's does.
 */
export function relayUsageUnitsPathError(usage: UsageRule | undefined, base?: UsageRule): string | undefined {
	const pick = <K extends keyof UsageRule>(k: K) => {
		const own = usage?.[k];
		return own === undefined || own === null || own === "" ? base?.[k] : own;
	};
	const rate = pick("cost_per_unit");
	const measure = pick("units_measure");
	const path = (pick("units_path") ?? "").toString().trim();
	if (typeof rate === "number" && rate > 0 && measure !== "body_bytes" && measure !== "body_chars" && !path) {
		return base ? i18n.t("validation.relays.unitsPathRequiredRoute") : i18n.t("validation.relays.unitsPathRequired");
	}
	return undefined;
}

export const relayUsageSchema = relayUsageBaseSchema.superRefine((usage, ctx) => {
	const message = relayUsageUnitsPathError(usage);
	if (message) ctx.addIssue({ code: "custom", message, path: ["units_path"] });
});

// The relay route import's URL source. The gateway fetches it, so only an absolute http(s) URL is sent;
// anything else is refused on the field rather than as a fetch error.
export const relayOpenAPISpecUrlSchema = z.string().trim().refine(isHttpUrl, msg("validation.relays.absoluteUrl"));

/**
 * Whether one path segment is a pattern the gateway accepts, as Go's path.Match parses it: a \ must
 * escape something, and a [...] class must close and hold at least one character or range, with no
 * bare - or ] where a character is expected.
 */
export function isValidRelayGlobSegment(segment: string): boolean {
	let i = 0;
	const char = (): boolean => {
		if (i >= segment.length || segment[i] === "-" || segment[i] === "]") return false;
		if (segment[i] === "\\" && ++i >= segment.length) return false;
		i++;
		return true;
	};
	while (i < segment.length) {
		if (segment[i] === "\\") {
			if (++i >= segment.length) return false;
			i++;
		} else if (segment[i] === "[") {
			i++;
			if (segment[i] === "^") i++;
			for (let ranges = 0; ; ranges++) {
				if (segment[i] === "]" && ranges > 0) {
					i++;
					break;
				}
				if (!char()) return false;
				if (segment[i] === "-") {
					i++;
					if (!char()) return false;
				}
			}
		} else {
			i++;
		}
	}
	return true;
}

// Mirrors the gateway's rule for a route or streaming path: rooted, at most one **, and every
// other segment a pattern it can parse.
const relayGlob = z
	.string()
	.trim()
	.min(1, msg("validation.relays.pathRequired"))
	.refine((p) => p.startsWith("/"), msg("validation.relays.pathMustStartWithSlash"))
	.refine(
		(p) =>
			p
				.slice(1)
				.split("/")
				.filter((s) => s === "**").length <= 1,
		msg("validation.relays.doubleStarOnce"),
	)
	.refine(
		(p) =>
			p
				.slice(1)
				.split("/")
				.every((s) => s === "**" || isValidRelayGlobSegment(s)),
		msg("validation.relays.malformedPattern"),
	);

export const relayAuthSchema = z
	.object({
		type: z.enum(["bearer", "header", "query", "basic", "aws_sigv4", "none"]),
		header_name: z.string().trim().optional(),
		query_param: z.string().trim().optional(),
		value_prefix: z.string().optional(),
		aws: z.object({ service: z.string().trim().optional() }).optional(),
	})
	.superRefine((auth, ctx) => {
		if (auth.type === "header" && !auth.header_name) {
			ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.headerNameRequired"), path: ["header_name"] });
		}
		if (auth.type === "query" && !auth.query_param) {
			ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.queryParamRequired"), path: ["query_param"] });
		}
		if (auth.type === "aws_sigv4") {
			const service = auth.aws?.service ?? "";
			if (!service) ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.awsServiceRequired"), path: ["aws", "service"] });
			else if (!/^[a-z0-9-]+$/.test(service))
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.awsServiceFormat"), path: ["aws", "service"] });
		}
	});

// A route's header matchers are edited as name/value pairs; a fully blank row is dropped on save,
// a half-filled one is an error so a strict route is never silently widened.
export const relayHeaderPairSchema = z
	.object({
		name: z
			.string()
			.trim()
			.refine((n) => !/[\s:/]/.test(n), msg("validation.relays.headerNameNoSpecial")),
		value: z.string().trim(),
	})
	.superRefine((pair, ctx) => {
		if (pair.name && !pair.value) ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.matcherNeedsValue"), path: ["value"] });
		if (!pair.name && pair.value) ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.matcherNeedsName"), path: ["name"] });
	});

// Forced body fields are edited as path/JSON pairs, checked as core's validateBodyOverrides does.
const relayBodyOverrideSegment = /^[A-Za-z0-9_-]+$/;

export function isRelayBodyOverridePath(path: string): boolean {
	// An all-digit key is an array index to the gateway's JSON setter, and -1 an array append.
	return path.split(".").every((segment) => relayBodyOverrideSegment.test(segment) && !/^[0-9]+$/.test(segment) && segment !== "-1");
}

// JSON.parse reads 1e400 as Infinity, which the API request would send as null.
export function hasNonFiniteNumber(value: unknown): boolean {
	if (typeof value === "number") return !Number.isFinite(value);
	if (Array.isArray(value)) return value.some(hasNonFiniteNumber);
	if (value && typeof value === "object") return Object.values(value).some(hasNonFiniteNumber);
	return false;
}

// Two paths that reach one parent key under different letter case (options.a, Options.b).
function parentCaseClash(a: string, b: string): boolean {
	const as = a.split(".");
	const bs = b.split(".");
	for (let i = 0; i < Math.min(as.length, bs.length) - 1; i++) {
		if (as[i] === bs[i]) continue;
		return as[i].toLowerCase() === bs[i].toLowerCase();
	}
	return false;
}

/** The non-blank field paths of a body overrides list. */
export const bodyOverridePaths = (pairs: { name: string }[] | undefined) => (pairs ?? []).map((pair) => pair.name.trim()).filter(Boolean);

/** The first relay and route path the gateway refuses together once the route's fields are merged over the relay's. */
export function bodyOverrideMergeClash(relayPaths: string[], routePaths: string[]): { relay: string; route: string } | undefined {
	const route = routePaths.filter(isRelayBodyOverridePath);
	for (const r of relayPaths) {
		// The route's field replaces a relay field at exactly the same path.
		if (!isRelayBodyOverridePath(r) || route.includes(r)) continue;
		const rl = r.toLowerCase();
		for (const p of route) {
			const pl = p.toLowerCase();
			if (rl === pl || rl.startsWith(pl + ".") || pl.startsWith(rl + ".") || parentCaseClash(r, p)) return { relay: r, route: p };
		}
	}
	return undefined;
}

/** Whether JSON text holds a whole number JavaScript cannot keep exactly, which a save would round. */
type RawJSON = { readonly rawJSON: string };
const jsonWithRaw = JSON as unknown as { rawJSON?: (text: string) => RawJSON };

/** Whether this browser can send a number's exact digits (JSON.rawJSON and the reviver's source text). */
export const exactJSONNumbers = typeof jsonWithRaw.rawJSON === "function";

/**
 * JSON.parse that keeps a number JSON would round (past 2^53, or written in more digits than a double
 * holds) as its exact digits; JSON.stringify writes them back unchanged. Without browser support it is
 * plain JSON.parse.
 */
export function parseJSONExact(text: string): unknown {
	if (!exactJSONNumbers) return JSON.parse(text);
	const reviver = (_key: string, value: unknown, context?: { source?: string }) =>
		typeof value === "number" && context?.source !== undefined && roundsWholeNumber(context.source)
			? jsonWithRaw.rawJSON!(context.source)
			: value;
	return JSON.parse(text, reviver as (key: string, value: unknown) => unknown);
}

/**
 * Whether a JSON number denotes a whole number that JSON.parse cannot hold exactly, in any spelling
 * (1.0, 1e3). Past 1e21 a number is written as a float anyway (1e300), so it is left alone.
 */
export function roundsWholeNumber(token: string): boolean {
	const m = /^(-?)(\d+)(?:\.(\d+))?(?:[eE]([+-]?\d+))?$/.exec(token);
	if (!m) return false;
	const [, sign, whole, frac = "", exp = "0"] = m;
	const digits = whole + frac;
	const shift = Number(exp) - frac.length;
	let exact: string;
	if (shift >= 0) {
		// A number typed in exponent form past 21 digits (1e300) is a float on purpose; one typed in full is checked.
		if (m[4] !== undefined && digits.replace(/^0+/, "").length + shift > 21) return false;
		exact = digits + "0".repeat(shift);
	} else {
		if (digits.length + shift <= 0) return false; // the point moves past every digit: below 1 (100e-4)
		if (!/^0*$/.test(digits.slice(digits.length + shift))) return false; // a fraction, not a whole number
		exact = digits.slice(0, digits.length + shift) || "0";
	}
	// Compared with the digits JSON writes out, not the double: 1000000000000000128 is exact but is sent as ...100.
	const sent = String(Number(token));
	// One that overflows to Infinity cannot be sent as typed either (a key written twice still reaches here).
	if (!Number.isFinite(Number(token))) return true;
	// A whole number that rounds to 1e21 or more is sent in exponent form (1e+21), so it changes too.
	if (/e/i.test(sent)) return true;
	return BigInt(sent) !== BigInt(sign + exact);
}

export function hasUnsafeInteger(text: string): boolean {
	return someNumberToken(text, roundsWholeNumber);
}

/** Whether a non-zero number in this JSON text reads as 0 (1e-400): saving it would send 0. */
export function hasVanishingNumber(text: string): boolean {
	return someNumberToken(text, (token) => Number(token) === 0 && /[1-9]/.test(token.split(/[eE]/)[0]));
}

// Tests each number written in JSON text, as written, skipping strings.
function someNumberToken(text: string, test: (token: string) => boolean): boolean {
	for (let i = 0; i < text.length; i++) {
		const c = text[i];
		if (c === '"') {
			for (i++; i < text.length && text[i] !== '"'; i++) if (text[i] === "\\") i++;
			continue;
		}
		if (c === "-" || (c >= "0" && c <= "9")) {
			const token = /^-?\d+(\.\d+)?([eE][+-]?\d+)?/.exec(text.slice(i))?.[0] ?? c;
			if (test(token)) return true;
			i += token.length - 1;
		}
	}
	return false;
}

export function isJSONText(text: string): boolean {
	if (!text.trim()) return false;
	try {
		JSON.parse(text);
		return true;
	} catch {
		return false;
	}
}

export const relayBodyOverridesSchema = z
	.array(z.object({ name: z.string().trim(), value: z.string().trim() }))
	.superRefine((pairs, ctx) => {
		const seen = new Map<string, number>();
		pairs.forEach((pair, i) => {
			if (!pair.name && !pair.value) return;
			if (!pair.name) {
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.bodyOverrideNeedsPath"), path: [i, "name"] });
				return;
			}
			if (!pair.value) ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.bodyOverrideNeedsValue"), path: [i, "value"] });
			else if (!isJSONText(pair.value))
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.bodyOverrideValueJson"), path: [i, "value"] });
			else if (hasNonFiniteNumber(JSON.parse(pair.value)))
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.bodyOverrideFiniteNumber"), path: [i, "value"] });
			else if (hasVanishingNumber(pair.value))
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.bodyOverrideTinyNumber"), path: [i, "value"] });
			// Where the browser can keep the digits (JSON.rawJSON) they are sent exactly, so nothing to refuse.
			else if (!exactJSONNumbers && hasUnsafeInteger(pair.value))
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.bodyOverrideUnsafeInteger"), path: [i, "value"] });
			if (!isRelayBodyOverridePath(pair.name)) {
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.bodyOverridePathFormat"), path: [i, "name"] });
				return;
			}
			const lower = pair.name.toLowerCase();
			if (seen.has(lower)) ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.bodyOverrideDup"), path: [i, "name"] });
			else seen.set(lower, i);
			const clash = pairs.slice(0, i).find((other) => isRelayBodyOverridePath(other.name) && parentCaseClash(other.name, pair.name));
			if (clash) {
				const parent = clash.name.split(".").find((segment, j) => segment !== pair.name.split(".")[j]);
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.bodyOverrideParentCase", { parent }), path: [i, "name"] });
			}
		});
		seen.forEach((i, lower) => {
			for (let prefix = lower; prefix.includes("."); ) {
				prefix = prefix.slice(0, prefix.lastIndexOf("."));
				const parent = seen.get(prefix);
				if (parent !== undefined)
					ctx.addIssue({
						code: "custom",
						message: i18n.t("validation.relays.bodyOverrideNested", { path: pairs[i].name, parent: pairs[parent].name }),
						path: [i, "name"],
					});
			}
		});
	});

// The longest a job may run before it is written off, as the gateway caps it (7 days), and its default.
const RELAY_JOB_MAX_TIMEOUT_SECONDS = 604800;
const RELAY_JOB_DEFAULT_TIMEOUT_SECONDS = 3600;

// A route's async job, edited in the async job sheet. The checks mirror the gateway's, so a refused
// save shows on the field instead of in a toast.
export const relayJobSchema = z
	.object({
		id_path: z.string().trim().min(1, msg("validation.relays.jobIdPath")),
		poll: z.object({
			method: z.string().optional(),
			path: z
				.string()
				.trim()
				.min(1, msg("validation.relays.pollPathRequired"))
				.refine((p) => p.startsWith("/"), {
					error: () => i18n.t("validation.relays.pollPathRooted", { example: `/jobs/${JOB_ID_PLACEHOLDER}` }),
				}),
			headers: z.record(z.string(), z.string()).optional(),
			body: z.string().optional(),
			content_type: z.string().optional(),
		}),
		status_path: z.string().trim().min(1, msg("validation.relays.statusPathRequired")),
		succeeded: z.array(z.string()).min(1, msg("validation.relays.succeededRequired")),
		failed: z.array(z.string()).optional(),
		// null is a cleared field: the editor keeps it so the control shows it empty, and cleanJob drops it.
		interval_seconds: z.number().int().min(1, msg("validation.relays.atLeastOneSecond")).nullish(),
		timeout_seconds: z
			.number()
			.int()
			.min(1, msg("validation.relays.atLeastOneSecond"))
			.max(RELAY_JOB_MAX_TIMEOUT_SECONDS, msg("validation.relays.jobTimeoutMax"))
			.nullish(),
		usage: relayUsageBaseSchema.optional(),
		reused_id_is_new_job: z.boolean().optional(),
	})
	.superRefine((job, ctx) => {
		const token = JOB_ID_PLACEHOLDER;
		// With a body the gateway sends its own Content-Type, so a header row of that name is not sent.
		const sentHeaders = Object.entries(job.poll.headers ?? {}).filter(
			([name]) => !job.poll.body || name.trim().toLowerCase() !== "content-type",
		);
		const mentioned = (job.poll.path + (job.poll.body ?? "") + sentHeaders.map(([, v]) => v).join("")).includes(token);
		if (!mentioned)
			ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.pollNeedsJobId", { token }), path: ["poll", "path"] });
		// A blank value is dropped from a route's matchers, so the status route built from it would match every call.
		for (const [name, value] of Object.entries(job.poll.headers ?? {}))
			if (name.trim() && !value.trim())
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.pollHeaderValueRequired", { name }), path: ["poll", "headers"] });
		const timeout = job.timeout_seconds ?? RELAY_JOB_DEFAULT_TIMEOUT_SECONDS;
		if (job.interval_seconds != null && job.interval_seconds > timeout)
			ctx.addIssue({
				code: "custom",
				message: i18n.t("validation.relays.jobIntervalOverTimeout", { timeout }),
				path: ["interval_seconds"],
			});
		// Folded like Go's strings.EqualFold, one character to one: "ſ" and "S" collide, "ß" and "SS" do not.
		const fold = (s: string) =>
			[...s]
				.map((c) => {
					const upper = c.toUpperCase();
					return [...upper].length === 1 ? upper.toLowerCase() : c.toLowerCase();
				})
				.join("");
		const failed = new Set((job.failed ?? []).map(fold));
		const both = job.succeeded.find((s) => failed.has(fold(s)));
		if (both !== undefined)
			ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.jobStatusBoth", { status: both }), path: ["failed"] });
	});

export const relayRouteFormSchema = z.object({
	id: z.string().optional(),
	method: z.enum(["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"]),
	path: relayGlob,
	headers: z.array(relayHeaderPairSchema).superRefine((pairs, ctx) => {
		const seen = new Set<string>();
		pairs.forEach((pair, i) => {
			const name = pair.name.trim().toLowerCase();
			if (!name) return;
			if (seen.has(name)) ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.headerMatchedDup"), path: [i, "name"] });
			seen.add(name);
		});
	}),
	enabled: z.boolean().optional(),
	billable: z.boolean().optional(),
	stream: z.boolean().optional(),
	usage: relayUsageBaseSchema.optional(),
	job: relayJobSchema.optional(),
	body_overrides: relayBodyOverridesSchema.optional(),
	inherit_body_overrides: z.boolean().optional(),
});

// The async job sheet: the start route with its job, which is required there.
export const relayAsyncJobFormSchema = relayRouteFormSchema.extend({ job: relayJobSchema });
export type RelayAsyncJobForm = z.infer<typeof relayAsyncJobFormSchema>;

// The endpoint editor form. Extra headers are edited as pairs; the credential is a SecretVar so env.
// and vault references round-trip, and a redacted value sent back keeps the stored secret.
export const relayNetworkFormSchema = z.object({
	timeout_seconds: z.number().int().min(0).optional(),
	stream_idle_timeout_in_seconds: z.number().int().min(0).optional(),
	max_conns_per_host: z.number().int().min(0).optional(),
	insecure_skip_verify: z.boolean().optional(),
	ca_cert_pem: z.string().optional(),
});

/** The route form schema inside a relay: the gateway refuses a route field that clashes with an inherited relay field. */
export function relayRouteFormSchemaFor(relayPaths: string[] | undefined) {
	return relayRouteFormSchema.superRefine((route, ctx) => {
		if (route.inherit_body_overrides === false || !relayPaths?.length) return;
		const pairs = route.body_overrides ?? [];
		const clash = bodyOverrideMergeClash(relayPaths, bodyOverridePaths(pairs));
		if (!clash) return;
		ctx.addIssue({
			code: "custom",
			message: i18n.t("validation.relays.bodyOverrideRelayConflict", { other: clash.relay }),
			path: ["body_overrides", pairs.findIndex((pair) => pair.name.trim() === clash.route), "name"],
		});
	});
}

export const relayFormSchema = z
	.object({
		name: z
			.string()
			.trim()
			.regex(/^[A-Za-z0-9._-]{1,64}$/, msg("validation.relays.relayNameFormat"))
			.refine((n) => n !== "." && n !== "..", msg("validation.relays.relayNameDots")),
		description: z.string().optional(),
		base_url: z
			.string()
			.trim()
			.refine((u) => {
				try {
					const parsed = new URL(u);
					return (
						(parsed.protocol === "http:" || parsed.protocol === "https:") &&
						!parsed.search &&
						!parsed.hash &&
						!parsed.username &&
						!parsed.password
					);
				} catch {
					return false;
				}
			}, msg("validation.relays.baseUrlFormat")),
		auth: relayAuthSchema,
		credential_value: _secretVarBase.optional(),
		aws: z
			.object({
				access_key: _secretVarBase.optional(),
				secret_key: _secretVarBase.optional(),
				session_token: _secretVarBase.optional(),
				region: _secretVarBase.optional(),
				role_arn: _secretVarBase.optional(),
				external_id: _secretVarBase.optional(),
				session_name: _secretVarBase.optional(),
			})
			.optional(),
		extra_headers: z.array(z.object({ name: z.string().trim(), value: _secretVarBase })).superRefine((pairs, ctx) => {
			// One value per header: a second row with the same name (any case) would replace the first.
			// A half-filled row is refused rather than silently dropped on save; a blank row is skipped.
			const seen = new Set<string>();
			pairs.forEach((pair, i) => {
				const name = pair.name.trim().toLowerCase();
				const hasValue = isSecretVarSet(pair.value);
				if (name && !hasValue)
					ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.headerValueRequired"), path: [i, "value"] });
				if (!name && hasValue) ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.headerNameEnter"), path: [i, "name"] });
				if (!name) return;
				if (seen.has(name)) ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.headerAlreadySet"), path: [i, "name"] });
				seen.add(name);
			});
		}),
		network: relayNetworkFormSchema,
		// "inherit" sends no proxy config (the global proxy applies); "none" is an explicit direct connection.
		proxy: z.object({
			type: z.enum(["inherit", "none", "http", "socks5", "environment"]),
			url: _secretVarBase.optional(),
			username: _secretVarBase.optional(),
			password: _secretVarBase.optional(),
			ca_cert_pem: _secretVarBase.optional(),
		}),
		usage: relayUsageSchema,
		streaming: z.object({
			// Validated as a whole so the message lands on streaming.paths, where the form shows it.
			// Blank lines are skipped: they are dropped on blur and on save.
			paths: z.array(z.string()).superRefine((paths, ctx) => {
				paths.forEach((p, i) => {
					if (!p.trim()) return;
					const parsed = relayGlob.safeParse(p);
					if (!parsed.success)
						ctx.addIssue({
							code: "custom",
							message: i18n.t("validation.relays.lineError", {
								line: i + 1,
								message: parsed.error.issues[0]?.message ?? i18n.t("validation.relays.invalidPath"),
							}),
						});
				});
			}),
		}),
		routes: z.array(relayRouteFormSchema),
		skip_route_check: z.boolean(),
		ignore_upstream_cost: z.boolean(),
		body_overrides: relayBodyOverridesSchema,
	})
	.superRefine((form, ctx) => {
		// The gateway checks each route's fields merged over the relay's, so a relay field can clash with a route's.
		const relayPaths = bodyOverridePaths(form.body_overrides);
		form.routes.forEach((route) => {
			if (route.inherit_body_overrides === false) return;
			const clash = bodyOverrideMergeClash(relayPaths, bodyOverridePaths(route.body_overrides));
			if (!clash) return;
			ctx.addIssue({
				code: "custom",
				message: i18n.t("validation.relays.bodyOverrideRouteConflict", { other: clash.route, route: `${route.method} ${route.path}` }),
				path: ["body_overrides", form.body_overrides.findIndex((pair) => pair.name.trim() === clash.relay), "name"],
			});
		});
		const type = form.auth.type;
		if (type === "aws_sigv4") {
			if (!isSecretVarSet(form.aws?.region))
				ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.regionSigV4"), path: ["aws", "region"] });
		} else if (type !== "none" && !isSecretVarSet(form.credential_value)) {
			ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.credentialRequired"), path: ["credential_value"] });
		}
		if ((form.proxy.type === "http" || form.proxy.type === "socks5") && !isSecretVarSet(form.proxy.url)) {
			ctx.addIssue({ code: "custom", message: i18n.t("validation.relays.proxyUrlRequired"), path: ["proxy", "url"] });
		}
		// The backend checks every route against the relay pricing it inherits, so a relay edit that
		// leaves a per-unit route without a units path is refused; say which route on the relay field.
		// A route that is not billed is never priced, and its hidden override is not saved.
		const broken = form.routes.find(
			(r) => (r.billable ?? routeBillableByDefault(r.method)) && r.usage && relayUsageUnitsPathError(r.usage, form.usage),
		);
		if (broken && !relayUsageUnitsPathError(form.usage)) {
			ctx.addIssue({
				code: "custom",
				message: i18n.t("validation.relays.unitsPathRequiredInherited", { method: broken.method, path: broken.path }),
				path: ["usage", "units_path"],
			});
		}
	});

export type RelayFormValues = z.infer<typeof relayFormSchema>;
export type RelayRouteForm = RelayFormValues["routes"][number];

// The sample call the Test tab sends to the usage preview; the path mirrors the relay's own guard.
export const relayPreviewSampleSchema = z.object({
	method: z.enum(["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"]),
	path: z
		.string()
		.trim()
		.min(1, msg("validation.relays.pathRequired"))
		.refine(
			(p) => p.startsWith("/") && !p.startsWith("//") && !p.includes("://") && !p.includes("\\"),
			msg("validation.relays.rootedPathSearch"),
		),
	status_code: z.number().int().min(100, msg("validation.relays.statusRange")).max(599, msg("validation.relays.statusRange")),
});
// Datasheet editor (app/workspace/datasheet-editor). An empty input or an "upstream"
// choice leaves the key out of the override, so it keeps following the synced
// datasheet. Pricing values are checked per field with pricingFieldError.
const datasheetTriState = z.enum(["upstream", "on", "off"]);
const datasheetLimit = z
	.string()
	.refine((v) => v.trim() === "" || (/^\d+$/.test(v.trim()) && Number(v) > 0), msg("validation.valueMustBeAPositiveWholeNumber"));

export const datasheetOverrideFormSchema = z
	.object({
		provider: z.string(),
		model: z.string(),
		mode: z.string(),
		isCustom: z.boolean(),
		limits: z.object({ context_length: datasheetLimit, max_input_tokens: datasheetLimit, max_output_tokens: datasheetLimit }),
		deprecated: datasheetTriState,
		pricingValues: z.record(z.string(), z.string()),
		flags: z.record(z.string(), datasheetTriState),
		otherParamsJSON: z.string(),
		preservedPricing: z.record(z.string(), z.unknown()),
	})
	.superRefine((data, ctx) => {
		if (data.isCustom) {
			if (!data.provider.trim()) ctx.addIssue({ code: "custom", path: ["provider"], message: i18n.t("validation.providerIsRequired") });
			if (!data.model.trim()) ctx.addIssue({ code: "custom", path: ["model"], message: i18n.t("validation.modelNameIsRequired") });
			if (!data.mode.trim()) ctx.addIssue({ code: "custom", path: ["mode"], message: i18n.t("validation.modeIsRequired") });
		}
		if (data.otherParamsJSON.trim() === "") return;
		let parsed: unknown;
		try {
			parsed = JSON.parse(data.otherParamsJSON);
		} catch {
			parsed = undefined;
		}
		if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
			ctx.addIssue({ code: "custom", path: ["otherParamsJSON"], message: i18n.t("validation.mustBeAJsonObject") });
		} else if ("provider" in parsed) {
			ctx.addIssue({ code: "custom", path: ["otherParamsJSON"], message: i18n.t("validation.providerCannotBePatched") });
		}
	});

export type DatasheetOverrideFormSchema = z.infer<typeof datasheetOverrideFormSchema>;
// modelRouterIdentitySchema is a model router's name and description, as the
// creation wizard and the router sheet ask for them.
export const modelRouterIdentitySchema = z.object({
	name: z.string().trim().min(1, msg("validation.nameIsRequired")),
	description: z.string().trim(),
});

export type ModelRouterIdentityFormSchema = z.infer<typeof modelRouterIdentitySchema>;

// The entity a non-global routing scope points at, named for its missing-entity message.
function modelRouterScopeNoun(scope: string): string {
	if (scope === "team") return i18n.t("routing.team", { ns: "models" });
	if (scope === "customer") return i18n.t("routing.customer", { ns: "models" });
	if (scope === "user") return i18n.t("routing.user", { ns: "models" });
	return i18n.t("routing.scopeVirtualKey", { ns: "models" });
}

// modelRouterSheetSchema is the router sheet's form: the router's name and
// description, whether it is on, and where it takes requests. The priority is
// kept as typed so a bad entry shows under its field; the condition is edited
// by the condition builder beside the form.
export const modelRouterSheetSchema = modelRouterIdentitySchema
	.extend({
		enabled: z.boolean(),
		chain: z.boolean(),
		empty_target: z.enum(["original_model", "next_router"]),
		scope: z.string(),
		scope_id: z.string(),
		priority: z.string(),
	})
	.superRefine((data, ctx) => {
		if (data.scope !== "global" && !data.scope_id.trim()) {
			ctx.addIssue({
				code: "custom",
				path: ["scope_id"],
				message: i18n.t("routing.scopeRequired", { ns: "models", scope: modelRouterScopeNoun(data.scope) }),
			});
		}
		const priority = Number(data.priority);
		if (data.priority.trim() === "" || !Number.isInteger(priority) || priority < 0) {
			ctx.addIssue({
				code: "custom",
				path: ["priority"],
				message: i18n.t("routing.modelRouters.routing.priorityInvalid", { ns: "models" }),
			});
		}
	});

export type ModelRouterSheetFormSchema = z.infer<typeof modelRouterSheetSchema>;