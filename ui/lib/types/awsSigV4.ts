import type { AWS_SIGV4_SERVICES } from "@/lib/constants/awsSigV4";
import type { SecretVar } from "./schemas";

export type AWSSigV4Service = (typeof AWS_SIGV4_SERVICES)[number];

// SigV4 signing of an upstream MCP server or agent: Bifrost signs every request with
// its own AWS identity, optionally assuming role_arn first. Values held in an env
// or vault reference are masked on GET; literals read back as set.
export interface AWSSigV4Config {
	region: SecretVar; // signing region, required
	service?: AWSSigV4Service; // empty: bedrock-agentcore
	role_arn?: SecretVar; // role to assume before signing
	external_id?: SecretVar; // needs role_arn
	session_name?: SecretVar; // needs role_arn; empty: bifrost-session
}