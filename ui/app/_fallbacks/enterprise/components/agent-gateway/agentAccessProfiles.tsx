// This no-op fallback keeps the extension point available when no custom access section is provided.
export default function AgentAccessProfiles(_props: { agentId: string; active: boolean }) {
	return null;
}