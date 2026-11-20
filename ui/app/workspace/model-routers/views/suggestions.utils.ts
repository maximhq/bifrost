import {
	COMPLEXITY_TIER_VALUES,
	SUGGESTION_RUN_WINDOW_DAYS,
	SUGGESTION_RUN_WINDOWS,
	UNMATCHED_TIER,
	type DecisionGuidanceDefaults,
	type DecisionTier,
	type EditableKeywordConfig,
	type ImpactCheck,
	type KeywordListKey,
	type Suggestion,
	type SuggestionCategory,
	type SuggestionRun,
	type SuggestionRunEstimate,
	type SuggestionRunWindow,
} from "@/lib/types/modelRouters";
import {
	isDecisionGuidanceEmpty,
	unsetDecisionGuidanceFills,
	usesDecision,
	type DecisionGuidanceField,
	type DecisionGuidanceFormValues,
} from "./classifierFormSchema";

// Staging is how a suggestion reaches the phrase bank: its phrases are added to
// the draft lists, where they can be edited or taken back, and the page's Save
// applies them with every other edit. Once the save succeeds the staged
// suggestions are marked accepted, so later runs leave them alone.

export interface StagedSuggestion {
	id: string;
	tier: DecisionTier;
	// The draft list it was added to: a semantic router's phrases, or a
	// decision-model router's tier examples or tier signals. The draft holds
	// all of them at once, and the same text can be in more than one.
	list: StagingList;
	// The phrases as they now stand in the draft, edits included.
	phrases: string[];
	// Names this acceptance, so an Undo shown for it takes back no later one.
	token?: number;
}

export const TIER_LIST_KEYS: Record<DecisionTier, KeywordListKey> = {
	SIMPLE: "simple_keywords",
	MEDIUM: "medium_keywords",
	COMPLEX: "complex_keywords",
};

// normalizePhrase is the gateway's phrase identity: it lowercases and trims
// before embedding, so two spellings that differ only in case are one phrase.
export function normalizePhrase(phrase: string): string {
	return phrase.trim().toLowerCase();
}

// bankPhrases is every phrase in the draft, normalized.
export function bankPhrases(keywords: EditableKeywordConfig): Set<string> {
	return new Set([...keywords.simple_keywords, ...keywords.medium_keywords, ...keywords.complex_keywords].map(normalizePhrase));
}

// newPhrases is what staging phrases would actually add: blanks and phrases
// already somewhere in the bank are left out, since the gateway would refuse a
// phrase listed under two tiers.
export function newPhrases(keywords: EditableKeywordConfig, phrases: string[]): string[] {
	const seen = bankPhrases(keywords);
	const out: string[] = [];
	for (const phrase of phrases) {
		const key = normalizePhrase(phrase);
		if (!key || seen.has(key)) continue;
		seen.add(key);
		out.push(phrase.trim());
	}
	return out;
}

// addPhrases appends phrases to a tier's list.
export function addPhrases(keywords: EditableKeywordConfig, tier: DecisionTier, phrases: string[]): EditableKeywordConfig {
	const key = TIER_LIST_KEYS[tier];
	return { ...keywords, [key]: [...keywords[key], ...phrases] };
}

// removePhrases takes phrases back out of a tier's list.
export function removePhrases(keywords: EditableKeywordConfig, tier: DecisionTier, phrases: string[]): EditableKeywordConfig {
	const key = TIER_LIST_KEYS[tier];
	const drop = new Set(phrases);
	return { ...keywords, [key]: keywords[key].filter((phrase) => !drop.has(phrase)) };
}

// replacePhrase swaps one staged phrase for its edited text in place.
export function replacePhrase(keywords: EditableKeywordConfig, tier: DecisionTier, from: string, to: string): EditableKeywordConfig {
	const key = TIER_LIST_KEYS[tier];
	return { ...keywords, [key]: keywords[key].map((phrase) => (phrase === from ? to : phrase)) };
}

// A decision-model router's suggestions are examples and signals for its
// decision guidance. Staging edits them through the same helpers as phrases,
// with each tier's examples (or signals) standing in for that tier's phrase
// list: criteriaLists reads them that way and withCriteriaLists writes them
// back.
export type SuggestionKind = "phrases" | "examples";
export type StagingList = "phrases" | "examples" | "signals";
type CriteriaList = Exclude<StagingList, "phrases">;

type TierCriteria = Record<DecisionTier, { definition: string; signals: string[]; examples: string[] }>;

export function criteriaLists(criteria: TierCriteria, list: CriteriaList): EditableKeywordConfig {
	return {
		simple_keywords: criteria.SIMPLE[list],
		medium_keywords: criteria.MEDIUM[list],
		complex_keywords: criteria.COMPLEX[list],
	};
}

export function withCriteriaLists<T extends TierCriteria>(criteria: T, list: CriteriaList, lists: EditableKeywordConfig): T {
	return {
		...criteria,
		SIMPLE: { ...criteria.SIMPLE, [list]: lists.simple_keywords },
		MEDIUM: { ...criteria.MEDIUM, [list]: lists.medium_keywords },
		COMPLEX: { ...criteria.COMPLEX, [list]: lists.complex_keywords },
	};
}

// stagingReady reports whether staging can add to the draft now. Each of a
// decision tier's lists saves whole, replacing the shipped one, so staging
// waits until the shipped defaults have filled every field still to be filled
// from them (unsetDecisionGuidanceFills, given the saved overrides and which
// fields were edited): staged into before that, a save would send the staged
// items alone and drop the shipped ones. A saved custom definition fills the
// draft before the defaults arrive, so a draft that is not empty is not yet
// one that is filled.
export function stagingReady(
	kind: SuggestionKind,
	criteria: TierCriteria | undefined,
	defaults: DecisionGuidanceDefaults | undefined,
	saved: Parameters<typeof unsetDecisionGuidanceFills>[1],
	edited: (tier: DecisionTier, field: DecisionGuidanceField) => boolean,
): boolean {
	if (kind === "phrases") return true;
	if (defaults === undefined || criteria === undefined || isDecisionGuidanceEmpty({ criteria })) return false;
	const current: DecisionGuidanceFormValues = { criteria };
	return unsetDecisionGuidanceFills(current, saved, defaults, edited).length === 0;
}

// draftTestable says whether what is staged can be tested now. The gateway
// tests against the saved router: examples only while it is saved as a
// decision-model router, phrases only while it is saved as a semantic one
// (a router saved with no classifier is semantic), so a classifier switched
// in the draft is tested once the switch is saved.
export function draftTestable(kind: SuggestionKind, savedClassifier: string | undefined): boolean {
	if (kind === "examples") return savedClassifier === "decision";
	return !savedClassifier || savedClassifier === "semantic";
}

// StagingRefusal is why staging a suggestion added nothing: no room in its
// list, every item listed already, a signal with the draft on a classifier
// other than the decision model, which has no signal lists, or staging that
// is still closed ("notReady": the router's settings or the shipped defaults
// have not loaded, so nothing was checked against the lists).
export type StagingRefusal = "atCap" | "duplicate" | "needsDecision" | "notReady";

// StageResult is what staging one suggestion did: how many items it added,
// why it added none, and the list it was staged into (null when it had none).
export type StageResult = { added: number; refusal: StagingRefusal | null; list: StagingList | null; token?: number };

// stagingRefusal says why staging a suggestion adds nothing, from the items
// it would add that are not listed yet (fresh) and the room its tier has:
// "duplicate" when there are none, whatever room is left, "atCap" when they do
// not all fit, and null when they are staged. A suggestion is staged whole or
// not at all: accepting it on save marks every item in it accepted.
export function stagingRefusal(fresh: number, room: number): StagingRefusal | null {
	if (fresh === 0) return "duplicate";
	if (fresh > room) return "atCap";
	return null;
}

export type RefusalMessage =
	| "stagingNotReady"
	| "signalsNeedDecision"
	| "atCap"
	| "atCapExamples"
	| "atCapSignals"
	| "alreadyInBank"
	| "alreadyInExamples"
	| "alreadyInSignals";

// refusalMessage is the message for groups that staged nothing, named for the
// list they were meant for: staging still closed first, since nothing was
// checked then; a signal refused with the draft off the decision
// model first, since saying so is what lets it be accepted; then room, when
// any group was refused for room; otherwise already listed. With no refusal
// recorded it falls back to the kind staged.
export function refusalMessage(kind: SuggestionKind, refusals: { refusal: StagingRefusal; list: StagingList | null }[]): RefusalMessage {
	if (refusals.some((r) => r.refusal === "notReady")) return "stagingNotReady";
	if (refusals.some((r) => r.refusal === "needsDecision")) return "signalsNeedDecision";
	const atCap = refusals.find((r) => r.refusal === "atCap");
	const list = (atCap ?? refusals[0])?.list ?? (kind === "examples" ? "examples" : "phrases");
	if (atCap) return list === "signals" ? "atCapSignals" : list === "examples" ? "atCapExamples" : "atCap";
	return list === "signals" ? "alreadyInSignals" : list === "examples" ? "alreadyInExamples" : "alreadyInBank";
}

// dragRows is what a drag starting on a row carries: the selection when the
// row is selected, else the row. Signals go with it: a signal can be dropped
// on another tier as it can be set to one.
export function dragRows<T extends Pick<Suggestion, "id" | "category">>(row: T, selected: Set<string>, selectedRows: T[]): T[] {
	return selected.has(row.id) ? selectedRows : [row];
}

export function exampleLists(criteria: TierCriteria): EditableKeywordConfig {
	return criteriaLists(criteria, "examples");
}

// isSignal reports whether a suggestion is a decision-model router's tier
// signal: one per row, written for its tier from several groups.
export function isSignal(suggestion: Pick<Suggestion, "category">): boolean {
	return suggestion.category === "signal";
}

// savedStagingLists is the draft lists a save of these values stores: the
// phrase lists always, and a decision router's examples and signals while the
// decision block is sent, as the classifier or as the semantic classifier's
// fallback (usesDecision). An entry staged into another list is not saved,
// so it is not shown as staged or marked accepted until a switch back.
export function savedStagingLists(values: { classifier: string; semantic: { fallback: string } }): StagingList[] {
	return usesDecision(values) ? ["phrases", "examples", "signals"] : ["phrases"];
}

// stagingListFor is the draft list a suggestion is added to; null for a
// signal while the draft is on a classifier with no signal lists.
export function stagingListFor(kind: SuggestionKind, suggestion: Pick<Suggestion, "category">): StagingList | null {
	if (isSignal(suggestion)) return kind === "examples" ? "signals" : null;
	return kind === "phrases" ? "phrases" : "examples";
}

// draftBarAction is the draft bar's main action: Review while the impact is
// not on screen and something staged is of the kind the current classifier
// tests, otherwise Apply.
export function draftBarAction({ onImpact, reviewable }: { onImpact: boolean; reviewable: boolean }): "review" | "apply" {
	return onImpact || !reviewable ? "apply" : "review";
}

// stagingWaitsForSettings reports whether the Suggestions tab says why its
// staging controls are locked: they stay locked until the router's settings
// and the shipped defaults have loaded (ready), which the tab says to whoever
// could stage. A save in flight locks them too, and says so itself.
export function stagingWaitsForSettings({
	canUpdate,
	isSaving,
	ready,
}: {
	canUpdate: boolean;
	isSaving: boolean;
	ready: boolean;
}): boolean {
	return canUpdate && !isSaving && !ready;
}

// stagingRoom is how many more items a tier's list can take: phrases share
// one bank-wide cap, while each decision tier holds its own count of examples
// and of signals (perTier, the bound of the list given).
export function stagingRoom(
	list: StagingList,
	lists: EditableKeywordConfig,
	tier: DecisionTier,
	phraseCap: number,
	perTier: number,
): number {
	if (list !== "phrases") return Math.max(0, perTier - lists[TIER_LIST_KEYS[tier]].length);
	const total = lists.simple_keywords.length + lists.medium_keywords.length + lists.complex_keywords.length;
	return Math.max(0, phraseCap - total);
}

// DEFAULT_IMPACT_SAMPLE is how many of the window's requests an impact check
// of a sample asks about unless told otherwise, and MAX_IMPACT_REQUESTS the
// most any check asks about, the whole window included.
export const DEFAULT_IMPACT_SAMPLE = 80;
export const MAX_IMPACT_REQUESTS = 10000;

// impactCheckSize reads the sample size typed for an impact check: a whole
// number from 1 to MAX_IMPACT_REQUESTS, or null when it is not one.
export function impactCheckSize(typed: string): number | null {
	if (!/^\d+$/.test(typed.trim())) return null;
	const n = Number(typed.trim());
	return n >= 1 && n <= MAX_IMPACT_REQUESTS ? n : null;
}

// ImpactCheckDraft is what an impact check is started with: the whole draft
// of a decision-model router's staged examples and signals, the suggestions
// they were staged from, and a key naming that draft, so a check can be told
// apart from the draft as it stands now.
export interface ImpactCheckDraft {
	examples: { tier: DecisionTier; text: string }[];
	signals: { tier: DecisionTier; text: string }[];
	suggestionIds: string[];
	key: string;
}

// impactCheckDraft builds an impact check's draft from the staged entries:
// examples and signals each in the order staged, blank text left out, and a
// key of what the decision model reads: each tier's examples and signals in
// their order (the model reads a tier's list as given), whatever the order
// across tiers and lists. The key is of the text the check sends, its case
// kept.
export function impactCheckDraft(staged: StagedSuggestion[], baseline = ""): ImpactCheckDraft {
	const examples: ImpactCheckDraft["examples"] = [];
	const signals: ImpactCheckDraft["signals"] = [];
	const suggestionIds: string[] = [];
	for (const entry of staged) {
		if (entry.list !== "examples" && entry.list !== "signals") continue;
		const items = entry.phrases.map((text) => text.trim()).filter((text) => text !== "");
		if (items.length === 0) continue;
		(entry.list === "signals" ? signals : examples).push(...items.map((text) => ({ tier: entry.tier, text })));
		if (!suggestionIds.includes(entry.id)) suggestionIds.push(entry.id);
	}
	// Each line names its place in its tier's list, so the lines can be
	// sorted without losing the order within a tier.
	const placed = new Map<string, number>();
	const line = (list: string, item: { tier: string; text: string }) => {
		const at = placed.get(`${list}\u0000${item.tier}`) ?? 0;
		placed.set(`${list}\u0000${item.tier}`, at + 1);
		return `${list}\u0000${item.tier}\u0000${String(at).padStart(4, "0")}\u0000${item.text}`;
	};
	// The suggestions it was staged from are part of it: the check asks about
	// their own requests.
	// The gateway fills the focus in the order the suggestions are sent, so
	// they are sent in the order the key reads them.
	suggestionIds.sort();
	const lines = [
		...examples.map((e) => line("e", e)),
		...signals.map((e) => line("s", e)),
		...suggestionIds.map((id) => `g\u0000${id}`),
	].sort();
	// The saved decision settings the draft is added to are part of it too,
	// so a check of the same draft over other saved settings reads as stale.
	if (baseline) lines.push(`b\u0000${baseline}`);
	return { examples, signals, suggestionIds, key: draftKeyHash(lines.join("\n")) };
}

// decisionCheckBaseline names the saved decision settings an impact check
// asks with: a stable text of them, the same whatever order their keys are in.
// The confidence floor is left out: the check compares the tiers the model
// picks, whatever its confidence.
export function decisionCheckBaseline(decision: unknown): string {
	if (decision && typeof decision === "object" && !Array.isArray(decision)) {
		const { min_confidence: _floor, ...asked } = decision as Record<string, unknown>;
		return stableJSON(asked);
	}
	return stableJSON(decision ?? null);
}

function stableJSON(value: unknown): string {
	if (Array.isArray(value)) return `[${value.map(stableJSON).join(",")}]`;
	if (value && typeof value === "object") {
		const entries = Object.entries(value as Record<string, unknown>)
			.filter(([, v]) => v !== undefined)
			.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
		return `{${entries.map(([k, v]) => `${JSON.stringify(k)}:${stableJSON(v)}`).join(",")}}`;
	}
	return JSON.stringify(value);
}

// guidanceIsSavedWithStaged reports whether the draft's decision guidance is
// the saved guidance with the staged examples and signals appended to their
// tiers, which is what an impact check tests: any other edit (a saved example
// removed, a definition or saved signal changed) would be saved by Apply and
// not checked.
export function guidanceIsSavedWithStaged(live: TierCriteria, saved: TierCriteria, staged: StagedSuggestion[]): boolean {
	const added = (tier: DecisionTier, list: StagingList) =>
		staged.filter((entry) => entry.list === list && entry.tier === tier).flatMap((entry) => entry.phrases);
	return COMPLEXITY_TIER_VALUES.every((tier) => {
		const want = {
			...saved[tier],
			examples: [...saved[tier].examples, ...added(tier, "examples")],
			signals: [...saved[tier].signals, ...added(tier, "signals")],
		};
		return stableJSON(live[tier]) === stableJSON(want);
	});
}

// draftKeyHash is a short stable name for a draft: two 32-bit FNV-1a hashes
// of it, in hex. It only tells drafts apart; nothing is checked with it.
function draftKeyHash(text: string): string {
	let a = 0x811c9dc5;
	let b = 0x01000193 ^ text.length;
	for (let i = 0; i < text.length; i++) {
		const c = text.charCodeAt(i);
		a = Math.imul(a ^ c, 0x01000193) >>> 0;
		b = Math.imul(b ^ c, 0x5bd1e995) >>> 0;
	}
	return a.toString(16).padStart(8, "0") + b.toString(16).padStart(8, "0");
}

// impactCheckEnded is whether an impact check is over: it succeeded, failed or
// was cancelled, so reading it again changes nothing.
export function impactCheckEnded(check: Pick<ImpactCheck, "status"> | undefined): boolean {
	return check?.status === "succeeded" || check?.status === "failed" || check?.status === "cancelled";
}

// impactCheckProgress is how far an impact check has got, from 0 to 100:
// asking takes the run, with reading the window and pricing the ends.
export function impactCheckProgress(check: Pick<ImpactCheck, "status" | "stage" | "asked" | "to_ask">): number {
	if (check.status === "succeeded") return 100;
	switch (check.stage) {
		case "asking":
			return check.to_ask > 0 ? 5 + Math.round((90 * Math.min(check.asked, check.to_ask)) / check.to_ask) : 5;
		case "pricing":
			return 95;
		default:
			return 0;
	}
}

// listSections splits a decision-model router's list into its tier signals
// and its example groups, each in the order listed; a section with no rows is
// left out.
export function listSections<T extends Pick<Suggestion, "category">>(groups: T[]): { key: "signals" | "examples"; rows: T[] }[] {
	const signals = groups.filter(isSignal);
	const examples = groups.filter((group) => !isSignal(group));
	return [
		{ key: "signals" as const, rows: signals },
		{ key: "examples" as const, rows: examples },
	].filter((section) => section.rows.length > 0);
}

// stagedPhraseCount is how many phrases staging has added to the draft.
export function stagedPhraseCount(staged: StagedSuggestion[]): number {
	return staged.reduce((sum, entry) => sum + entry.phrases.length, 0);
}

// stillStaged drops staged entries whose phrases are no longer in the draft,
// which happens when a phrase is removed from the list on the configuration
// tab: the suggestion is then no longer being accepted. listsOf gives the
// draft lists of each staging list, undefined while they are unknown or not
// the classifier's: an entry staged into those is left out, so nothing done
// with the staged entries touches an item of another list with the same text.
export function stillStaged(
	staged: StagedSuggestion[],
	listsOf: (list: StagingList) => EditableKeywordConfig | undefined,
): StagedSuggestion[] {
	return staged
		.map((entry) => {
			const lists = listsOf(entry.list);
			const list = new Set(lists ? lists[TIER_LIST_KEYS[entry.tier]] : []);
			return { ...entry, phrases: entry.phrases.filter((phrase) => list.has(phrase)) };
		})
		.filter((entry) => entry.phrases.length > 0);
}

// A suggestion can be staged into more than one list (its phrases while the
// draft is semantic, its examples while it is a decision model), once into
// each, so a staged entry is named by the suggestion and the list it went
// to. Staging it again replaces the entry of that list; unstaging or editing
// it leaves its entries in other lists as they are.

function isStaged(entry: StagedSuggestion, id: string, list: StagingList): boolean {
	return entry.id === id && entry.list === list;
}

// stagedForKind is the entries in the lists the kind stages into: phrases
// entries while the draft is semantic, examples and signals entries while it
// is a decision model. A suggestion has at most one of them, so it is what a
// suggestion's row shows and acts on.
export function stagedForKind(staged: StagedSuggestion[], kind: SuggestionKind): StagedSuggestion[] {
	return staged.filter((entry) => (entry.list === "phrases") === (kind === "phrases"));
}

// stagedEntryFor is the suggestion's entry in the lists the kind stages
// into.
export function stagedEntryFor(staged: StagedSuggestion[], id: string, kind: SuggestionKind): StagedSuggestion | undefined {
	return stagedForKind(staged, kind).find((entry) => entry.id === id);
}

// entryToUnstage is the suggestion's entry an unstage of that kind takes
// back, with the items its list still holds. The kind can be one the draft no
// longer stages into or saves (an Undo after a classifier switch), so each
// entry is read against its own list, whatever the draft's classifier.
export function entryToUnstage(
	staged: StagedSuggestion[],
	id: string,
	kind: SuggestionKind,
	listsOf: (list: StagingList) => EditableKeywordConfig,
	token?: number,
): StagedSuggestion | undefined {
	const entry = stagedEntryFor(stillStaged(staged, listsOf), id, kind);
	// An Undo names the acceptance it was shown for: once the group was taken
	// back and staged again, that Undo has nothing left to take back.
	if (entry && token !== undefined && entry.token !== token) return undefined;
	return entry;
}

// stagedIds is the suggestions staged, each once, though one can be staged
// into more than one list: what is counted as staged and marked accepted.
export function stagedIds(staged: StagedSuggestion[]): string[] {
	return [...new Set(staged.map((entry) => entry.id))];
}

// withStaged is staged with entry in place of its suggestion's entry of the
// same list.
export function withStaged(staged: StagedSuggestion[], entry: StagedSuggestion): StagedSuggestion[] {
	return [...staged.filter((candidate) => !isStaged(candidate, entry.id, entry.list)), entry];
}

// withoutStaged is staged without the suggestion's entry of that list.
export function withoutStaged(staged: StagedSuggestion[], id: string, list: StagingList): StagedSuggestion[] {
	return staged.filter((candidate) => !isStaged(candidate, id, list));
}

// withStagedEdit is staged with one phrase of the suggestion's entry of that
// list replaced.
export function withStagedEdit(staged: StagedSuggestion[], id: string, list: StagingList, from: string, to: string): StagedSuggestion[] {
	return staged.map((candidate) =>
		isStaged(candidate, id, list)
			? { ...candidate, phrases: candidate.phrases.map((phrase) => (phrase === from ? to : phrase)) }
			: candidate,
	);
}

export interface SuggestionFilter {
	query: string;
	category: SuggestionCategory | "all";
}

// filterSuggestions narrows the list by a search over phrases and reason, and
// by category, keeping the gateway's order (largest cluster first).
export function filterSuggestions(suggestions: Suggestion[], { query, category }: SuggestionFilter, hidden: Set<string>): Suggestion[] {
	const needle = query.trim().toLowerCase();
	return suggestions.filter((suggestion) => {
		if (hidden.has(suggestion.id)) return false;
		if (category !== "all" && suggestion.category !== category) return false;
		if (!needle) return true;
		return [...suggestion.phrases, suggestion.reason ?? "", suggestion.nearest_phrase ?? ""].some((text) =>
			text.toLowerCase().includes(needle),
		);
	});
}

// categoryCounts counts suggestions per category, for the filter menu.
export function categoryCounts(suggestions: Suggestion[], hidden: Set<string>): Record<SuggestionCategory | "all", number> {
	const counts: Record<SuggestionCategory | "all", number> = {
		all: 0,
		uncovered: 0,
		weak: 0,
		misrouted: 0,
		mixed: 0,
		template: 0,
		signal: 0,
	};
	for (const suggestion of suggestions) {
		if (hidden.has(suggestion.id)) continue;
		counts.all += 1;
		if (suggestion.category in counts) counts[suggestion.category] += 1;
	}
	return counts;
}
// availableWindows lists the run windows that fit in the lookback: a longer
// one would read vectors that have already been swept.
export function availableWindows(lookbackDays: number): SuggestionRunWindow[] {
	return SUGGESTION_RUN_WINDOWS.filter((value) => SUGGESTION_RUN_WINDOW_DAYS[value] <= lookbackDays);
}

// canStartRun reports whether an estimate leaves a run anything to read: a
// request in the window, or a backfill from logs that could not be counted
// (the run plans it again and may find requests there).
export function canStartRun(estimate: SuggestionRunEstimate): boolean {
	return estimate.requests > 0 || estimate.backfill_unknown === true;
}

// proposedTier is the tier a suggestion proposes, or null when the tier
// model was not confident enough to propose one: the operator decides.
export function proposedTier(suggestion: Pick<Suggestion, "tier" | "confidence">): DecisionTier | null {
	if (suggestion.confidence?.toLowerCase() === "low") return null;
	return (COMPLEXITY_TIER_VALUES as readonly string[]).includes(suggestion.tier) ? suggestion.tier : null;
}

export interface RoutingShare {
	tier: DecisionTier | typeof UNMATCHED_TIER;
	count: number;
}

// routingSplit is where a group's requests route today, busiest tier first,
// with the requests no phrase matches last.
export function routingSplit(routing: Suggestion["current_routing"] | undefined): RoutingShare[] {
	const shares: RoutingShare[] = [];
	for (const tier of [...COMPLEXITY_TIER_VALUES, UNMATCHED_TIER] as const) {
		const count = routing?.[tier] ?? 0;
		if (count > 0) shares.push({ tier, count });
	}
	return shares.sort((a, b) => {
		if ((a.tier === UNMATCHED_TIER) !== (b.tier === UNMATCHED_TIER)) return a.tier === UNMATCHED_TIER ? 1 : -1;
		return b.count - a.count;
	});
}

// runInProgress reports whether a run has not ended yet.
export function runInProgress(run: Pick<SuggestionRun, "status"> | undefined): boolean {
	return run?.status === "queued" || run?.status === "running";
}

// runProgress is how far a running run has got, from 0 to 1: a fixed share
// per stage, with the suggesting stage, the long one, moving as its groups
// are asked about.
export function runProgress(run: Pick<SuggestionRun, "status" | "stage" | "clusters_asked" | "clusters_done">): number {
	if (run.status === "queued") return 0;
	switch (run.stage) {
		case "backfilling":
			return 0.02;
		case "reading":
			return 0.05;
		case "clustering":
			return 0.2;
		case "suggesting":
			return 0.3 + (run.clusters_asked > 0 ? 0.6 * Math.min(1, run.clusters_done / run.clusters_asked) : 0);
		case "signals":
			return 0.92;
		case "saving":
			return 0.95;
		default:
			return 0;
	}
}

// runWindowDays is how many days of traffic a run read, at least one.
export function runWindowDays(run: Pick<SuggestionRun, "started_at" | "window_start">): number {
	const ms = new Date(run.started_at).getTime() - new Date(run.window_start).getTime();
	return Math.max(1, Math.round(ms / (24 * 60 * 60 * 1000)));
}

// The steps of a run's breakdown: requests narrowed to the requests in groups,
// then groups narrowed to the groups shown. A step that took nothing away is
// left out.
export type BreakdownStep =
	| "window"
	| "skipped"
	| "ungrouped"
	| "grouped"
	| "decided"
	| "overLimit"
	| "failed"
	| "covered"
	| "incoherent"
	| "unreadable"
	| "shown";

export interface BreakdownRow {
	step: BreakdownStep;
	value: number;
	// total starts a section, minus takes away from it, result is what is left.
	kind: "total" | "minus" | "result";
	unit: "requests" | "groups";
}

export function runBreakdown(run: SuggestionRun): BreakdownRow[] {
	const counted = run.requests_clustered + run.requests_assigned;
	const rows: BreakdownRow[] = [
		{ step: "window", value: run.requests_read, kind: "total", unit: "requests" },
		{ step: "skipped", value: run.requests_skipped, kind: "minus", unit: "requests" },
		{ step: "ungrouped", value: Math.max(0, counted - run.requests_grouped), kind: "minus", unit: "requests" },
		{ step: "grouped", value: run.clusters, kind: "result", unit: "groups" },
		{ step: "decided", value: run.clusters_decided, kind: "minus", unit: "groups" },
		{ step: "overLimit", value: run.clusters_over_limit, kind: "minus", unit: "groups" },
		{ step: "failed", value: run.clusters_failed, kind: "minus", unit: "groups" },
		{ step: "covered", value: run.clusters_covered, kind: "minus", unit: "groups" },
		{ step: "incoherent", value: run.clusters_incoherent, kind: "minus", unit: "groups" },
		{ step: "unreadable", value: run.clusters_unreadable, kind: "minus", unit: "groups" },
		{ step: "shown", value: run.created + run.refreshed, kind: "result", unit: "groups" },
	];
	return rows.filter((row) => row.kind !== "minus" || row.value > 0);
}

// stagedAdditions is the staged suggestions' phrases by tier, as an impact
// replay takes them: added to the router's saved phrases for the replay only.
export function stagedAdditions(staged: StagedSuggestion[]): Partial<Record<DecisionTier, string[]>> {
	const out: Partial<Record<DecisionTier, string[]>> = {};
	for (const entry of staged) {
		const phrases = entry.phrases.map((text) => text.trim()).filter((text) => text !== "");
		if (phrases.length > 0) out[entry.tier] = [...(out[entry.tier] ?? []), ...phrases];
	}
	return out;
}