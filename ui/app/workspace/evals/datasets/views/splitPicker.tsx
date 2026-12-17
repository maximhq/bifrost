import { Button } from "@/components/ui/button";
import { Combobox, ComboboxContent, ComboboxItem, ComboboxList } from "@/components/ui/combobox";
import { PopoverTrigger } from "@/components/ui/popover";
import type { DatasetSplit } from "@/lib/types/evalDatasets";
import { ChevronUp, Plus } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

interface SplitPickerProps {
	splits: DatasetSplit[];
	onPick: (split: DatasetSplit) => void;
	// Makes a split with this name and uses it.
	onCreate: (name: string) => void;
}

/** "Add to split": search the splits and pick one, or type a new name to make it. Opens upwards. */
export function SplitPicker({ splits, onPick, onCreate }: SplitPickerProps) {
	const { t } = useTranslation("config");
	const [open, setOpen] = useState(false);
	const [search, setSearch] = useState("");

	const term = search.trim();
	const matches = splits.filter((split) => split.name.toLowerCase().includes(term.toLowerCase()));
	const canCreate = term !== "" && !splits.some((split) => split.name.toLowerCase() === term.toLowerCase());
	const onOpenChange = (next: boolean) => {
		setOpen(next);
		if (!next) setSearch("");
	};

	return (
		<Combobox open={open} onOpenChange={onOpenChange} inputValue={search} onInputValueChange={setSearch}>
			<PopoverTrigger asChild>
				<Button variant="outline" size="sm" data-testid="dataset-add-to-split-btn">
					{t("evals.datasets.splits.addRows")}
					<ChevronUp className="h-3.5 w-3.5" />
				</Button>
			</PopoverTrigger>
			<ComboboxContent side="top" className="w-64" shouldFilter={false}>
				<ComboboxList searchPlaceholder={t("evals.datasets.splits.searchPlaceholder")} showSearchIcon>
					{matches.map((split) => (
						<ComboboxItem
							key={split.id}
							value={split.id}
							onSelect={() => {
								onOpenChange(false);
								onPick(split);
							}}
							data-testid={`dataset-split-option-${split.name}`}
						>
							<span className="min-w-0 grow truncate">{split.name}</span>
							<span className="text-muted-foreground shrink-0 text-xs">{split.row_count}</span>
						</ComboboxItem>
					))}
					{canCreate && (
						<ComboboxItem
							value="__create__"
							onSelect={() => {
								onOpenChange(false);
								onCreate(term);
							}}
							data-testid="dataset-split-option-create"
						>
							<Plus className="size-3.5 shrink-0" />
							<span className="min-w-0 grow truncate">{t("evals.datasets.splits.createNamed", { name: term })}</span>
						</ComboboxItem>
					)}
					{matches.length === 0 && !canCreate && (
						<p className="text-muted-foreground px-2 py-4 text-center text-xs">{t("evals.datasets.splits.typeToCreate")}</p>
					)}
				</ComboboxList>
			</ComboboxContent>
		</Combobox>
	);
}