import { configureStore } from "@reduxjs/toolkit";
import { setupListeners } from "@reduxjs/toolkit/query";
import { baseApi } from "./apis/baseApi";
import { appReducer, pluginReducer, providerReducer } from "./slices";
import { middleware as enterpriseMiddleware, reducers as enterpriseReducers, type EnterpriseState } from "@enterprise/lib/store/slices";
// Importing enterprise APIs triggers their self-injection into baseApi
import "@enterprise/lib/store/apis";
// Edition registrations fill the OSS runtime registries before first render.
import "@enterprise/lib/registrations/index";

export const store = configureStore({
	reducer: {
		// RTK Query API
		[baseApi.reducerPath]: baseApi.reducer,
		// App state slice
		app: appReducer,
		// Provider state slice
		provider: providerReducer,
		// Plugin state slice
		plugin: pluginReducer,
		// Enterprise reducers (if available)
		...enterpriseReducers,
	},
	middleware: (getDefaultMiddleware) =>
		getDefaultMiddleware({
			serializableCheck: {
				// Ignore these action types for RTK Query
				ignoredActions: [
					"persist/PERSIST",
					"persist/REHYDRATE",
					"api/executeQuery/pending",
					"api/executeQuery/fulfilled",
					"api/executeQuery/rejected",
					"api/executeMutation/pending",
					"api/executeMutation/fulfilled",
					"api/executeMutation/rejected",
				],
				// Ignore these field paths in all actions
				ignoredActionsPaths: ["meta.arg", "payload.timestamp"],
				// Ignore these paths in the state
				ignoredPaths: ["api.queries", "api.mutations"],
			},
		}).concat(baseApi.middleware, ...enterpriseMiddleware),
	devTools: process.env.NODE_ENV !== "production",
});

// RTK Query only tracks window focus and connectivity once these listeners are
// attached. Without them `config.focused` is frozen at store creation, so an app
// first loaded in a background tab never runs any `skipPollingIfUnfocused` poll.
setupListeners(store.dispatch);

export type RootState = ReturnType<typeof store.getState> & EnterpriseState;

export type AppDispatch = typeof store.dispatch;