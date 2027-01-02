import {
	Boxes,
	Briefcase,
	Building,
	Building2,
	Factory,
	Folder,
	Globe,
	Landmark,
	Layers,
	type LucideIcon,
	MapPin,
	Network,
	Package,
	Shield,
	Store,
	Users,
	WalletCards,
} from "lucide-react";

// Icon names a type may carry, normalized to lowercase without separators.
const ICONS: Record<string, LucideIcon> = {
	boxes: Boxes,
	briefcase: Briefcase,
	building: Building,
	building2: Building2,
	factory: Factory,
	folder: Folder,
	globe: Globe,
	landmark: Landmark,
	layers: Layers,
	mappin: MapPin,
	network: Network,
	package: Package,
	shield: Shield,
	store: Store,
	users: Users,
	walletcards: WalletCards,
};

// Built-in types keep the icons their sidebar entries always had when the type names none.
const DEFAULT_BY_SLUG: Record<string, LucideIcon> = {
	team: Building,
	business_unit: Building2,
	customer: WalletCards,
};

/** The icon names the type editor offers. */
export const ENTITY_ICON_NAMES = Object.keys(ICONS);

/** Resolves a type's icon name to a component, with a neutral fallback. */
export function entityTypeIcon(icon: string | undefined, slug?: string): LucideIcon {
	const key = (icon ?? "").toLowerCase().replace(/[^a-z0-9]/g, "");
	return ICONS[key] ?? (slug ? DEFAULT_BY_SLUG[slug] : undefined) ?? Boxes;
}

export function EntityTypeIcon({ icon, slug, className }: { icon?: string; slug?: string; className?: string }) {
	const Icon = entityTypeIcon(icon, slug);
	return <Icon className={className} />;
}