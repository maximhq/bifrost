// Signing names an aws_sigv4 upstream may use, default first. Mirrors the server's allowlist.
export const AWS_SIGV4_SERVICES = ["bedrock-agentcore", "aws-mcp", "lambda", "execute-api"] as const;