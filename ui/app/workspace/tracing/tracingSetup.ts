/** How an SDK authenticates, which decides the key lines of each setup. */
export type SetupKeyMode = "none" | "admin" | "apiKey";

/**
 * How SDKs authenticate on this gateway, known once its connect info has loaded: an API key on
 * enterprise, otherwise the dashboard credentials when admin auth is on and nothing when it is off.
 */
export function setupKeyMode(info: { auth_required: boolean } | undefined, isEnterprise: boolean): SetupKeyMode | undefined {
	if (!info) return undefined;
	if (isEnterprise) return "apiKey";
	return info.auth_required ? "admin" : "none";
}

/** The environment each SDK needs to send its traces to this gateway. */
export function sdkSetup(endpoints: Record<string, string>, mode: SetupKeyMode): { sdk: string; setup: string }[] {
	// With no auth there is no key line at all: nothing to send.
	const key = mode === "admin" ? "<username>:<password>" : mode === "apiKey" ? "<tracing API key>" : "";
	const line = (name: string, value: string) => (value ? `\n${name}=${value}` : "");
	// The Langfuse SDK turns itself off without both keys, so both are always set. Bifrost reads the
	// secret key as the credential: the dashboard password, the API key, or anything when auth is off.
	const langfuseKeys =
		mode === "admin"
			? { public: "<username>", secret: "<password>" }
			: mode === "apiKey"
				? { public: "bifrost", secret: "<tracing API key>" }
				: { public: "pk-unused", secret: "sk-unused" };
	return [
		{ sdk: "Braintrust", setup: `BRAINTRUST_APP_URL=${endpoints.braintrust}${line("BRAINTRUST_API_KEY", key)}` },
		{
			sdk: "Langfuse",
			setup: `LANGFUSE_BASE_URL=${endpoints.langfuse}${line("LANGFUSE_PUBLIC_KEY", langfuseKeys.public)}${line("LANGFUSE_SECRET_KEY", langfuseKeys.secret)}`,
		},
		{ sdk: "Arize / Phoenix", setup: `endpoint=${endpoints.arize}/v1/traces${line("api_key", key)}` },
		{
			sdk: "OpenTelemetry",
			// The endpoint serves OTLP over HTTP; the gRPC listener, when on, has a port of its own.
			setup: `OTEL_EXPORTER_OTLP_ENDPOINT=${endpoints.otel}${line("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")}${line("OTEL_EXPORTER_OTLP_HEADERS", key ? `Authorization=${key}` : "")}`,
		},
	];
}