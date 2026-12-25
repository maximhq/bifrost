import { Database, Landmark, Link2, Network, Shuffle, Split, Workflow } from "lucide-react";
import { useTheme } from "next-themes";
import { useState, type CSSProperties, type ReactElement } from "react";
import { cn } from "../utils";
import { withBasePath } from "@/lib/utils/basePath";
import { ProviderLabels } from "./logs";

type IconSize = "xs" | "sm" | "md" | "lg" | "xl" | number;
type IconProps = {
	size?: IconSize;
	className?: string;
	theme?: string;
};

// Size mapping in pixels
const sizeMap: Record<string, number> = {
	xs: 20,
	sm: 32,
	md: 40,
	lg: 48,
	xl: 64,
};

// Function to resolve size value
const resolveSize = (size: IconSize): number => {
	if (typeof size === "number") return size;
	return sizeMap[size] || sizeMap.md;
};

type ProviderIconAsset = string | { light: string; dark: string };

// Provider icons served as static public assets under ui/public so the 100 KB of
// brand SVG markup stays out of the shared JS bundle. Monochrome / theme-aware
// marks ship light and dark variants so they stay legible in both themes.
const PROVIDER_ICON_ASSETS = {
	anthropic: { light: "/images/providers/anthropic.svg", dark: "/images/providers/anthropic-dark.svg" },
	azure: "/images/azure.webp",
	bedrock: "/images/providers/bedrock.svg",
	bedrock_mantle: "/images/providers/bedrock.svg",
	sagemaker: "/images/providers/sagemaker.svg",
	cerebras: { light: "/images/providers/cerebras.svg", dark: "/images/providers/cerebras-dark.svg" },
	deepseek: "/images/providers/deepseek.svg",
	cohere: "/images/providers/cohere.svg",
	elevenlabs: "/images/providers/elevenlabs.svg",
	groq: "/images/providers/groq.svg",
	mistral: "/images/providers/mistral.svg",
	ollama: { light: "/images/providers/ollama.svg", dark: "/images/providers/ollama-dark.svg" },
	parasail: "/images/providers/parasail.svg",
	perplexity: "/images/providers/perplexity.svg",
	"opencode-go": { light: "/images/providers/opencode-go.svg", dark: "/images/providers/opencode-go-dark.svg" },
	"opencode-zen": { light: "/images/providers/opencode-zen.svg", dark: "/images/providers/opencode-zen-dark.svg" },
	sgl: "/images/sgl.webp",
	openai: { light: "/images/providers/openai.svg", dark: "/images/providers/openai-dark.svg" },
	vertex: "/images/providers/vertex.svg",
	gemini: "/images/providers/gemini.svg",
	openrouter: { light: "/images/providers/openrouter.svg", dark: "/images/providers/openrouter-dark.svg" },
	huggingface: "/images/providers/huggingface.svg",
	nebius: "/images/nebius.webp",
	laya: "/images/laya.png",
	nimble: "/images/nimble.png",
	clef: "/images/clef.png",
	xai: { light: "/images/providers/xai.svg", dark: "/images/providers/xai-dark.svg" },
	replicate: { light: "/images/providers/replicate.svg", dark: "/images/providers/replicate-dark.svg" },
	vllm: "/images/providers/vllm.svg",
	runway: { light: "/images/providers/runway.svg", dark: "/images/providers/runway-dark.svg" },
	runware: { light: "/images/providers/runware.svg", dark: "/images/providers/runware-dark.svg" },
	fireworks: "/images/providers/fireworks.svg",
	sarvam: { light: "/images/providers/sarvam.svg", dark: "/images/providers/sarvam-dark.svg" },
	wafer: "/images/providers/wafer.svg",
	minimax: "/images/providers/minimax.svg",
	byteplus: "/images/providers/byteplus.svg",
	machgen: "/images/providers/machgen.svg",
	baseten: { light: "/images/providers/baseten.svg", dark: "/images/providers/baseten-dark.svg" },
	kimchi: "/images/providers/kimchi.svg",
	alchemy: "/images/providers/alchemy.svg",
	databricks: "/images/databricks.svg",
	cloudflare: "/images/providers/cloudflare.svg",
	"github-copilot": { light: "/images/providers/github-copilot.svg", dark: "/images/providers/github-copilot-dark.svg" },
	typesafe: { light: "/images/providers/typesafe.svg", dark: "/images/providers/typesafe-dark.svg" },
	soniox: "/images/soniox.svg",
	coreweave_forge: "/images/coreweave-forge.webp",
	uncensoredlabs: { light: "/images/providers/uncensoredlabs.svg", dark: "/images/providers/uncensoredlabs-dark.svg" },
} as const satisfies Record<string, ProviderIconAsset>;

export type ProviderIconType = keyof typeof PROVIDER_ICON_ASSETS;

/** Resolves the public asset URL for a provider icon, respecting the active theme and runtime base path. */
export function providerIconUrl(provider: ProviderIconType, theme?: string): string {
	const asset: ProviderIconAsset = PROVIDER_ICON_ASSETS[provider];
	const path = typeof asset === "string" ? asset : theme === "dark" ? asset.dark : asset.light;
	return withBasePath(path);
}

type ProviderIconComponent = (props?: IconProps) => ReactElement;

/**
 * A provider's logo. It sits next to the provider's name almost everywhere, so it is decorative and
 * left out of the accessible name. If the file fails to load (an older server answering during a
 * rolling deploy does not have it), the provider's initial takes its place instead of a broken image.
 */
function ProviderIconImage({ provider, size = "md", className = "", theme }: IconProps & { provider: ProviderIconType }) {
	const resolvedSize = resolveSize(size);
	const src = providerIconUrl(provider, theme);
	const [failedSrc, setFailedSrc] = useState<string | null>(null);
	if (failedSrc === src) {
		const label = ProviderLabels[provider as keyof typeof ProviderLabels] ?? provider;
		// The default size goes through a variable and classes, so a caller's size classes replace
		// it the way they size the image, and the letter scales with whatever box that leaves.
		return (
			<span
				aria-hidden="true"
				data-testid="provider-icon-fallback"
				style={{ "--icon-size": `${resolvedSize}px` } as CSSProperties}
				className={cn(
					"bg-muted text-muted-foreground inline-flex h-(--icon-size) w-(--icon-size) items-center justify-center overflow-hidden rounded font-semibold uppercase leading-none [container-type:size]",
					className,
				)}
			>
				<span className="text-[60cqh]">{label.charAt(0)}</span>
			</span>
		);
	}
	return (
		<img
			src={src}
			alt=""
			aria-hidden="true"
			width={resolvedSize}
			height={resolvedSize}
			loading="lazy"
			decoding="async"
			onError={() => setFailedSrc(src)}
			className={cn("object-contain", className)}
		/>
	);
}

function createProviderIcon(provider: ProviderIconType): ProviderIconComponent {
	return (props: IconProps = {}) => <ProviderIconImage provider={provider} {...props} />;
}

// Provider Icons with theme awareness where applicable
export const ProviderIcons = Object.fromEntries(
	(Object.keys(PROVIDER_ICON_ASSETS) as ProviderIconType[]).map((provider) => [provider, createProviderIcon(provider)]),
) as Record<ProviderIconType, ProviderIconComponent>;

// Routing Engine Icons
export const RoutingEngineUsedIcons = {
	"routing-rule": ({ className = "h-5 w-5 text-blue-800" }: { className?: string } = {}) => <Network className={className} />,
	"model-router": ({ className = "h-5 w-5 text-indigo-800" }: { className?: string } = {}) => <Split className={className} />,
	governance: ({ className = "h-5 w-5 text-green-800" }: { className?: string } = {}) => <Landmark className={className} />,
	loadbalancing: ({ className = "h-5 w-5 text-orange-800" }: { className?: string } = {}) => <Shuffle className={className} />,
	"model-catalog": ({ className = "h-5 w-5 text-purple-800" }: { className?: string } = {}) => <Database className={className} />,
	"session-affinity": ({ className = "h-5 w-5 text-teal-800" }: { className?: string } = {}) => <Link2 className={className} />,
	core: ({ className = "h-5 w-5 text-sky-800" }: { className?: string } = {}) => <Workflow className={className} />,
} as const;

export type RoutingEngineType = keyof typeof RoutingEngineUsedIcons;

// Edge-to-edge marks read larger than the padded ones at the same box size; scale them back
// optically, leaving the layout box alone. Classes are spelled out so Tailwind can see them.
const OPTICAL_SCALE: Partial<Record<keyof typeof ProviderIcons, string>> = {
	azure: "scale-[0.82]",
	sgl: "scale-[0.82]",
	nebius: "scale-[0.82]",
	databricks: "scale-[0.86]",
};

export const RenderProviderIcon = ({ provider, ...props }: IconProps & { provider: keyof typeof ProviderIcons }) => {
	const { resolvedTheme } = useTheme();
	const IconComponent = ProviderIcons[provider];
	return IconComponent
		? IconComponent({
				...props,
				theme: resolvedTheme,
				className: cn("w-5 h-5 shrink-0", OPTICAL_SCALE[provider], props.className),
			})
		: null;
};

// A custom provider has no mark of its own, so it borrows the one for the wire format it
// speaks. Without the fallback RenderProviderIcon draws nothing at all for it.
export const resolveProviderIconKey = (name: string, baseProviderType?: string): ProviderIconType | undefined => {
	// Own-property checks, not `in`: `in` walks the prototype chain, so a provider named
	// `__proto__` or `toString` would resolve to something off Object.prototype that
	// RenderProviderIcon then calls as a component.
	const candidate = (hasIcon(name) ? name : baseProviderType) as ProviderIconType | undefined;
	return candidate && hasIcon(candidate) ? candidate : undefined;
};

const hasIcon = (name: string) => Object.prototype.hasOwnProperty.call(ProviderIcons, name);

export default ProviderIcons;