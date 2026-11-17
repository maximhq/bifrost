import { createContext, useContext } from "react";

// RBAC Resource Names (must match backend definitions)
export enum RbacResource {
	GuardrailsConfig = "GuardrailsConfig",
	GuardrailsProviders = "GuardrailsProviders",
	GuardrailRules = "GuardrailRules",
	UserProvisioning = "UserProvisioning",
	Cluster = "Cluster",
	Settings = "Settings",
	Users = "Users",
	Logs = "Logs",
	Observability = "Observability",
	Dashboard = "Dashboard",
	VirtualKeys = "VirtualKeys",
	ModelProvider = "ModelProvider",
	Plugins = "Plugins",
	MCPGateway = "MCPGateway",
	AgentGateway = "AgentGateway",
	AgentLogs = "AgentLogs",
	Relays = "Relays",
	RelayLogs = "RelayLogs",
	MCPToolGroups = "MCPToolGroups",
	VirtualMCPs = "VirtualMCPs",
	MCPLogs = "MCPLogs",
	AdaptiveRouter = "AdaptiveRouter",
	AuditLogs = "AuditLogs",
	Customers = "Customers",
	BusinessUnits = "BusinessUnits",
	Teams = "Teams",
	// Records of custom entity types; built-in types keep their own resources.
	Entities = "Entities",
	// Defining entity types and the relations between them.
	EntityTypes = "EntityTypes",
	RBAC = "RBAC",
	Governance = "Governance",
	RoutingRules = "RoutingRules",
	Routers = "Routers",
	PromptRepository = "PromptRepository",
	PromptDeploymentStrategy = "PromptDeploymentStrategy",
	AccessProfiles = "AccessProfiles",
	Projects = "Projects",
	APIKeys = "APIKeys",
	Inference = "Inference",
	Metrics = "Metrics",
	FeatureFlags = "FeatureFlags",
	CircuitBreaker = "CircuitBreaker",
	Devices = "Devices",
	Inventory = "Inventory",
	EdgeConfig = "EdgeConfig",
	SkillsRepository = "SkillsRepository",
	Notifications = "Notifications",
	Warp = "Warp",
	WarpSession = "WarpSession",
	BackgroundJobs = "BackgroundJobs",
	Alerting = "Alerting",
	Datasheet = "Datasheet",
	FinOps = "FinOps",
}

// RBAC Operation Names (must match backend definitions)
export enum RbacOperation {
	Read = "Read",
	View = "View",
	Create = "Create",
	Update = "Update",
	Delete = "Delete",
	Reveal = "Reveal",
	Download = "Download",
	CreateStandalone = "CreateStandalone",
	ViewAs = "ViewAs",
}

interface RbacContextType {
	isAllowed: (resource: RbacResource, operation: RbacOperation) => boolean;
	permissions: Record<string, Record<string, boolean>>;
	isLoading: boolean;
	refetch: () => void;
}

const RbacContext = createContext<RbacContextType | null>(null);

// Dummy provider that allows all permissions
export function RbacProvider({ children }: { children: React.ReactNode }) {
	return (
		<RbacContext.Provider
			value={{
				isAllowed: () => true, // Always allow in OSS
				permissions: {},
				isLoading: false,
				refetch: () => {},
			}}
		>
			{children}
		</RbacContext.Provider>
	);
}

// Hook that always returns true (no restrictions in OSS)
export function useRbac(_resource: RbacResource, _operation: RbacOperation): boolean {
	return true;
}

// Hook to access full RBAC context
export function useRbacContext() {
	const context = useContext(RbacContext);
	if (!context) {
		// Return dummy values if used outside provider
		return {
			isAllowed: () => true,
			permissions: {},
			isLoading: false,
			refetch: () => {},
		};
	}
	return context;
}