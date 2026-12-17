import { describe, expect, it } from "vitest";
import { sdkSetup, setupKeyMode, type SetupKeyMode } from "./tracingSetup";

const endpoints = {
	braintrust: "http://gw/tracing/braintrust",
	langfuse: "http://gw/tracing/langfuse",
	arize: "http://gw/tracing/arize",
	otel: "http://gw/tracing/otel",
};

describe("sdkSetup", () => {
	it("selects OTLP over HTTP for OpenTelemetry in every auth mode", () => {
		for (const mode of ["none", "admin", "apiKey"] as SetupKeyMode[]) {
			const otel = sdkSetup(endpoints, mode).find((row) => row.sdk === "OpenTelemetry");
			expect(otel?.setup).toContain("OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf");
			expect(otel?.setup).toContain("OTEL_EXPORTER_OTLP_ENDPOINT=http://gw/tracing/otel");
		}
	});
});

describe("setupKeyMode", () => {
	it("is known only once the connect info has loaded, enterprise included", () => {
		expect(setupKeyMode(undefined, true)).toBeUndefined();
		expect(setupKeyMode(undefined, false)).toBeUndefined();
		expect(setupKeyMode({ auth_required: true }, true)).toBe("apiKey");
		expect(setupKeyMode({ auth_required: true }, false)).toBe("admin");
		expect(setupKeyMode({ auth_required: false }, false)).toBe("none");
	});
});