import i18n, { NAMESPACES, i18nReady } from "./index";

// Unit tests import helpers directly without mounting the router, so preload all English
// namespaces into the shared i18n instance. Tests verifying lazy boot reset modules first.
await i18nReady;
await i18n.loadNamespaces([...NAMESPACES]);