import { CodeModeLimitsSection } from "@/app/workspace/config/views/codeModeLimitsSection";
import { Button } from "@/components/ui/button";
import { CodeEditor } from "@/components/ui/codeEditor";
import { FormControl, FormDescription, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import type { StarlarkPluginLimits } from "@/lib/types/plugins";
import { UploadIcon } from "lucide-react";
import { useEffect, useRef } from "react";
import { useFormContext } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import {
	createUploadTracker,
	MAX_STARLARK_SOURCE_BYTES,
	readStarlarkFile,
	STARLARK_LIMIT_FIELDS,
	type StarlarkSourceMode,
} from "./starlarkSourceFragment.utils";

// The form fields a Starlark plugin's code lives in, shared by the install sheet and the plugin view.
export interface StarlarkSourceFormFields {
	sourceMode: StarlarkSourceMode;
	path: string;
	source: string;
	sha256: string;
	starlarkLimits?: StarlarkPluginLimits;
	sourceUploading?: boolean; // a picked .star file is still being read; the form refuses to submit meanwhile
}

interface StarlarkSourceFragmentProps {
	disabled?: boolean;
}

// Where a Starlark plugin's script comes from: written (or uploaded) into the editor, or loaded from a
// .star path or an allowlisted URL with an optional sha256 pin. Also holds the per-hook-call limits.
export function StarlarkSourceFragment({ disabled = false }: StarlarkSourceFragmentProps) {
	const { t } = useTranslation("governance");
	const form = useFormContext<StarlarkSourceFormFields>();
	const fileInputRef = useRef<HTMLInputElement>(null);
	const trackerRef = useRef<ReturnType<typeof createUploadTracker> | null>(null);
	if (trackerRef.current === null) {
		trackerRef.current = createUploadTracker((pending) => form.setValue("sourceUploading", pending, { shouldValidate: true }));
	}
	const uploads = trackerRef.current;
	const sourceMode = form.watch("sourceMode");

	// A read still running when the fragment goes away (another plugin was opened) must not land in
	// whatever the form holds next.
	useEffect(() => () => uploads.cancel(), [uploads]);
	// A reset restores the form's values, sourceUploading included, and the read must not replace them.
	const formUploading = form.watch("sourceUploading");
	useEffect(() => uploads.syncFormPending(formUploading), [uploads, formUploading]);

	const handleUpload = async (file: File | undefined) => {
		if (!file) return;
		const upload = uploads.start();
		try {
			const result = await readStarlarkFile(file);
			// A newer file, an edit typed meanwhile, or leaving the plugin cancelled this read.
			if (!uploads.finish(upload)) return;
			if ("error" in result) {
				toast.error(
					result.error === "notStarFile"
						? t("plugins.notStarFile")
						: t("plugins.sourceTooLarge", { max: MAX_STARLARK_SOURCE_BYTES / 1024 }),
				);
				return;
			}
			form.setValue("source", result.text, { shouldDirty: true, shouldValidate: true });
		} catch {
			if (!uploads.finish(upload)) return;
			toast.error(t("plugins.uploadFailed"));
		} finally {
			if (fileInputRef.current) fileInputRef.current.value = "";
		}
	};

	return (
		<div className="space-y-4" data-testid="plugin-starlark-source">
			<FormField
				control={form.control}
				name="sourceMode"
				render={({ field }) => (
					<FormItem>
						<FormLabel>{t("plugins.scriptSource")}</FormLabel>
						<Tabs
							value={field.value}
							onValueChange={(value) => {
								field.onChange(value as StarlarkSourceMode);
								void form.trigger();
							}}
						>
							<TabsList>
								<TabsTrigger value="inline" disabled={disabled} data-testid="plugin-source-mode-inline">
									{t("plugins.sourceInline")}
								</TabsTrigger>
								<TabsTrigger value="path" disabled={disabled} data-testid="plugin-source-mode-path">
									{t("plugins.sourcePath")}
								</TabsTrigger>
							</TabsList>
						</Tabs>
					</FormItem>
				)}
			/>

			{sourceMode === "inline" ? (
				<FormField
					control={form.control}
					name="source"
					render={({ field }) => (
						<FormItem>
							<div className="flex items-center justify-between">
								<FormLabel>{t("plugins.scriptStar")}</FormLabel>
								<input
									ref={fileInputRef}
									type="file"
									accept=".star"
									className="hidden"
									data-testid="plugin-source-upload-input"
									onChange={(e) => void handleUpload(e.target.files?.[0])}
								/>
								<Button
									type="button"
									variant="outline"
									size="sm"
									disabled={disabled}
									onClick={() => fileInputRef.current?.click()}
									data-testid="plugin-source-upload"
								>
									<UploadIcon className="h-4 w-4" />
									{t("plugins.uploadStar")}
								</Button>
							</div>
							<FormControl>
								<div className="rounded-sm border" data-testid="plugin-source-editor">
									<CodeEditor
										className="z-0 w-full"
										minHeight={240}
										maxHeight={520}
										code={field.value}
										lang="python"
										readonly={disabled}
										onChange={(value) => {
											uploads.cancel(); // what the user types wins over a file still being read
											field.onChange(value);
										}}
										options={{
											scrollBeyondLastLine: false,
											lineNumbers: "on",
											alwaysConsumeMouseWheel: false,
										}}
									/>
								</div>
							</FormControl>
							<FormDescription>{t("plugins.scriptHelp")}</FormDescription>
							<FormMessage />
						</FormItem>
					)}
				/>
			) : (
				<>
					<FormField
						control={form.control}
						name="path"
						render={({ field }) => (
							<FormItem>
								<FormLabel>{t("plugins.scriptPathStar")}</FormLabel>
								<FormControl>
									<Input
										placeholder={t("plugins.scriptPathPlaceholder")}
										{...field}
										disabled={disabled}
										data-testid="plugin-source-path-input"
									/>
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={form.control}
						name="sha256"
						render={({ field }) => (
							<FormItem>
								<FormLabel>{t("plugins.sha256")}</FormLabel>
								<FormControl>
									<Input
										placeholder={t("plugins.sha256Placeholder")}
										{...field}
										disabled={disabled}
										className="font-mono"
										data-testid="plugin-source-sha256-input"
									/>
								</FormControl>
								<FormDescription>{t("plugins.sha256Help")}</FormDescription>
								<FormMessage />
							</FormItem>
						)}
					/>
				</>
			)}

			<FormField
				control={form.control}
				name="starlarkLimits"
				render={({ field }) => (
					<FormItem>
						<CodeModeLimitsSection<StarlarkPluginLimits>
							value={field.value}
							onChange={(value) => field.onChange(value)}
							disabled={disabled}
							fields={STARLARK_LIMIT_FIELDS}
							idPrefix="plugin-starlark-limit"
							testId="plugin-starlark-limits"
							title={t("plugins.limitsTitle")}
							description={t("plugins.limitsDescription")}
						/>
						<FormMessage />
					</FormItem>
				)}
			/>
		</div>
	);
}