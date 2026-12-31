import { useEffect, useState } from "react";
import { loadVoices, saveVoices, voiceScope, type SavedVoice } from "@/lib/live/voices";

type Directory = { scope: string; provider: string; credential: string; voices: SavedVoice[] };

// The directory stays browser-local because OpenAI has no public listing API.
// Its records are reloaded when switching credentials or the selected provider.
// 中文：官方无列表接口，切换供应商或凭据时加载对应的本地目录。
export function useLiveVoices(provider: string, credential: string, enabled: boolean) {
	const [directory, setDirectory] = useState<Directory>();
	const [storageError, setStorageError] = useState(false);
	useEffect(() => {
		if (!enabled) return;
		let active = true;
		setStorageError(false);
		void voiceScope(provider, credential)
			.then((scope) => {
				if (active) setDirectory({ scope, provider, credential, voices: loadVoices(scope) });
			})
			.catch(() => {
				if (active) setStorageError(true);
			});
		return () => {
			active = false;
		};
	}, [provider, credential, enabled]);

	const current = enabled && directory?.provider === provider && directory.credential === credential ? directory : undefined;
	return {
		scope: current?.scope,
		voices: current?.voices ?? [],
		storageError,
		update: (voices: SavedVoice[]) => {
			if (!current) return;
			// Keep the created ID usable in memory even when storage is full.
			// 即使本地存储失败，也保留刚创建的音色 ID 供当前页面使用。
			setDirectory((previous) => (previous?.scope === current.scope ? { ...previous, voices } : previous));
			try {
				saveVoices(current.scope, voices);
				setStorageError(false);
			} catch {
				setStorageError(true);
			}
		},
	};
}