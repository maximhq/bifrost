import { useEffect, useRef, useState } from "react";
import { listVoices, type VoiceDirectory } from "@/lib/live/voices";

type Directory = { scope: number; provider: string; credential: string; data: VoiceDirectory };
const EMPTY_DIRECTORY: VoiceDirectory = { built_in: ["marin"], custom: [], writable: false };

// Server state is fetched per selected credential/provider, never persisted in the
// browser. A short-lived scope number prevents selections from leaking across keys.
// 中文：按当前凭据与供应商查询服务端；不在浏览器保存音色目录或密钥。
export function useLiveVoices(provider: string, credential: string, enabled: boolean) {
	const [directory, setDirectory] = useState<Directory>();
	const [error, setError] = useState("");
	const scopeCounter = useRef(0);
	useEffect(() => {
		if (!enabled) return;
		const scope = ++scopeCounter.current;
		const controller = new AbortController();
		setError("");
		void listVoices(credential, provider, controller.signal)
			.then((data) => {
				if (!controller.signal.aborted) setDirectory({ scope, provider, credential, data });
			})
			.catch((issue) => {
				if (!controller.signal.aborted) setError(String(issue));
			});
		return () => controller.abort();
	}, [provider, credential, enabled]);
	const current = enabled && directory?.provider === provider && directory.credential === credential ? directory : undefined;
	const data = current?.data ?? EMPTY_DIRECTORY;
	const update = (next: VoiceDirectory) => {
		if (!current) return;
		setDirectory((previous) => (previous?.scope === current.scope ? { ...previous, data: next } : previous));
	};
	const refresh = async () => {
		const next = await listVoices(credential, provider);
		update(next);
		return next;
	};
	return { scope: current?.scope, builtIn: data.built_in, voices: data.custom, writable: data.writable, error, update, refresh };
}