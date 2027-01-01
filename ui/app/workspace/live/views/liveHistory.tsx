import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { getLocale } from "@/lib/i18n";
import type { LiveHistoryRecord } from "@/lib/live/history";
import { useTranslation } from "react-i18next";

export type HistorySelection = { record: LiveHistoryRecord; mode: "text" | "fork" };

interface Props {
	records: LiveHistoryRecord[];
	selection?: HistorySelection;
	busy: boolean;
	canSave: boolean;
	error: boolean;
	onSave: () => void;
	onSelect: (selection?: HistorySelection) => void;
	onRemove: (id: string) => void;
}

export default function LiveHistory({ records, selection, busy, canSave, error, onSave, onSelect, onRemove }: Props) {
	const { t } = useTranslation("live");
	return (
		<Card>
			<CardHeader>
				<CardTitle>{t("savedHistory")}</CardTitle>
			</CardHeader>
			<CardContent className="space-y-3">
				<p className="text-muted-foreground text-xs">{t("savedHistoryHint")}</p>
				<Button type="button" variant="outline" disabled={!canSave || busy} onClick={onSave} data-testid="live-save-history">
					{t("saveHistory")}
				</Button>
				{error && (
					<p role="alert" className="text-destructive text-sm">
						{t("historyStorageError")}
					</p>
				)}
				{selection && (
					<div className="space-y-2 rounded-sm border p-3" data-testid="live-history-selection">
						<p className="text-sm break-all">
							{t(selection.mode === "fork" ? "selectedFork" : "selectedText", { id: selection.record.id })}
						</p>
						<Button type="button" variant="ghost" size="sm" disabled={busy} onClick={() => onSelect()}>
							{t("clearHistorySelection")}
						</Button>
					</div>
				)}
				{records.length === 0 && <p className="text-muted-foreground text-sm">{t("noSavedHistory")}</p>}
				<div className="max-h-96 space-y-2 overflow-y-auto">
					{records.map((record) => (
						<div key={record.id} className="space-y-2 rounded-sm border p-3">
							<p className="text-sm font-medium break-all">
								{record.settings.model} · {new Date(record.savedAt).toLocaleString(getLocale())}
							</p>
							<p className="text-muted-foreground text-xs break-all">{record.id}</p>
							{record.input.length > 0 && <p className="line-clamp-2 text-sm break-words">{record.input.at(-1)?.content[0].text}</p>}
							<div className="flex flex-wrap gap-2">
								<Button
									type="button"
									size="sm"
									variant="outline"
									disabled={busy || !record.input.length}
									onClick={() => onSelect({ record, mode: "text" })}
									data-testid="live-history-text"
								>
									{t("resumeText")}
								</Button>
								<Button
									type="button"
									size="sm"
									variant="outline"
									disabled={busy || !record.forkable}
									onClick={() => onSelect({ record, mode: "fork" })}
									data-testid="live-history-fork"
								>
									{t("resumeFork")}
								</Button>
								<Button type="button" size="sm" variant="ghost" disabled={busy} onClick={() => onRemove(record.id)}>
									{t("removeLocalHistory")}
								</Button>
							</div>
						</div>
					))}
				</div>
			</CardContent>
		</Card>
	);
}