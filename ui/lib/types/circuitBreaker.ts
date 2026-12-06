// Wire shapes for the /api/circuit-breaker admin API. A policy targets one
// provider+model pair and reroutes to its fallback while the circuit is open.

export type CircuitBreakerOperator = "OR" | "AND";

export type CircuitBreakerSignalSource = "response_header";

export interface CircuitBreakerSignal {
	source: CircuitBreakerSignalSource;
	header_name: string;
	// Set header_value for an exact match, header_contains for a substring match,
	// or neither to trip whenever the header is present.
	header_value?: string;
	header_contains?: string;
}

export interface CircuitBreakerCondition {
	operator: CircuitBreakerOperator;
	signals: CircuitBreakerSignal[];
}

export interface CircuitBreakerPolicy {
	name: string;
	enabled: boolean;
	primary_provider: string;
	primary_model: string;
	// Empty means one shared circuit for all keys serving the primary route.
	primary_key_ids?: string[];
	fallback_provider: string;
	fallback_model: string;
	condition: CircuitBreakerCondition;
	// Read as nanoseconds; written as a Go duration string such as "30s".
	default_cooldown: number | string;
	cooldown_header?: string;
}

export interface CircuitBreakerPolicyRequest {
	name: string;
	enabled: boolean;
	primary_provider: string;
	primary_model: string;
	primary_key_ids: string[];
	fallback_provider: string;
	fallback_model: string;
	condition: CircuitBreakerCondition;
	default_cooldown: string;
	cooldown_header?: string;
}

export interface CircuitBreakerCircuitState {
	status: string;
	opened_at?: string;
	cooldown?: number;
	expires_at?: string;
}

export interface GetCircuitBreakerPoliciesResponse {
	policies: CircuitBreakerPolicy[];
	count: number;
}

export interface GetCircuitBreakerStateResponse {
	// The main circuit uses the policy name; a per-key sub-circuit uses
	// "<policy name>\0<key id>".
	circuits: Record<string, CircuitBreakerCircuitState>;
}

// The backend returns a duration in nanoseconds on reads and accepts Go
// duration strings on writes. Convert ns back to the shortest exact string.
export function cooldownToDurationString(value: number | string | undefined): string {
	if (typeof value === "string") {
		return value.trim() || "30s";
	}
	if (typeof value !== "number" || value <= 0) {
		return "30s";
	}
	const units: [number, string][] = [
		[3_600_000_000_000, "h"],
		[60_000_000_000, "m"],
		[1_000_000_000, "s"],
		[1_000_000, "ms"],
		[1_000, "us"],
	];
	for (const [unit, suffix] of units) {
		if (value >= unit && value % unit === 0) {
			return `${value / unit}${suffix}`;
		}
	}
	if (value < 1_000_000) {
		return `${value}ns`;
	}
	// A non-round value is still representable; nanoseconds are exact.
	return `${value}ns`;
}