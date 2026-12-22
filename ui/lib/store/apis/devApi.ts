import { baseApi } from "./baseApi";

// Memory statistics at a point in time
export interface MemoryStats {
	alloc: number;
	total_alloc: number;
	heap_inuse: number;
	heap_objects: number;
	sys: number;
}

// CPU statistics
export interface CPUStats {
	usage_percent: number;
	user_time: number;
	system_time: number;
}

// Runtime statistics
export interface RuntimeStats {
	num_goroutine: number;
	num_gc: number;
	gc_pause_ns: number;
	num_cpu: number;
	gomaxprocs: number;
}

// Allocation info for top allocations
export interface AllocationInfo {
	function: string;
	file: string;
	line: number;
	bytes: number;
	count: number;
	stack: string[];
}

// Single point in the metrics history
export interface HistoryPoint {
	timestamp: string;
	alloc: number;
	heap_inuse: number;
	goroutines: number;
	gc_pause_ns: number;
	cpu_percent: number;
}

// Complete pprof data response
export interface PprofData {
	timestamp: string;
	memory: MemoryStats;
	cpu: CPUStats;
	runtime: RuntimeStats;
	top_allocations: AllocationInfo[];
	inuse_allocations: AllocationInfo[];
	history: HistoryPoint[];
}

// Goroutine group representing goroutines with same stack trace
export interface GoroutineGroup {
	count: number;
	state: string;
	wait_reason?: string;
	wait_minutes?: number;
	top_func: string;
	stack: string[];
	category: "background" | "per-request" | "unknown";
}

// Goroutine health summary
export interface GoroutineSummary {
	background: number;
	per_request: number;
	long_waiting: number;
	potentially_stuck: number;
}

// Goroutine profile response
export interface GoroutineProfile {
	timestamp: string;
	total_goroutines: number;
	groups: GoroutineGroup[];
	summary: GoroutineSummary;
}

function injectDevEndpoints() {
	return baseApi.injectEndpoints({
		endpoints: (builder) => ({
			// Get dev pprof data - polls every 10 seconds
			getDevPprof: builder.query<PprofData, void>({
				query: () => ({
					url: "/dev/pprof",
				}),
			}),
			// Get goroutine profile for leak detection
			getDevGoroutines: builder.query<GoroutineProfile, void>({
				query: () => ({
					url: "/dev/pprof/goroutines",
				}),
			}),
		}),
	});
}

type DevApi = ReturnType<typeof injectDevEndpoints>;

// Safe production fallback so dev-only routes/components never crash if imported
// when endpoints are omitted from production builds.
const noopQueryResult = {
	data: undefined,
	currentData: undefined,
	error: undefined,
	isUninitialized: true,
	isLoading: false,
	isFetching: false,
	isSuccess: false,
	isError: false,
	refetch: () => ({}) as ReturnType<ReturnType<DevApi["useGetDevPprofQuery"]>["refetch"]>,
};

// Only inject /dev/pprof endpoints in development builds; Vite statically folds
// `import.meta.env.DEV` to `false` in production builds and tree-shakes them out.
export const devApi: DevApi | null = import.meta.env.DEV ? injectDevEndpoints() : null;

export const useGetDevPprofQuery: DevApi["useGetDevPprofQuery"] = devApi
	? devApi.useGetDevPprofQuery
	: ((() => noopQueryResult) as unknown as DevApi["useGetDevPprofQuery"]);

export const useLazyGetDevPprofQuery: DevApi["useLazyGetDevPprofQuery"] = devApi
	? devApi.useLazyGetDevPprofQuery
	: ((() => [
			() => Promise.resolve(noopQueryResult),
			noopQueryResult,
			{ lastArg: undefined },
		]) as unknown as DevApi["useLazyGetDevPprofQuery"]);

export const useGetDevGoroutinesQuery: DevApi["useGetDevGoroutinesQuery"] = devApi
	? devApi.useGetDevGoroutinesQuery
	: ((() => noopQueryResult) as unknown as DevApi["useGetDevGoroutinesQuery"]);

export const useLazyGetDevGoroutinesQuery: DevApi["useLazyGetDevGoroutinesQuery"] = devApi
	? devApi.useLazyGetDevGoroutinesQuery
	: ((() => [
			() => Promise.resolve(noopQueryResult),
			noopQueryResult,
			{ lastArg: undefined },
		]) as unknown as DevApi["useLazyGetDevGoroutinesQuery"]);