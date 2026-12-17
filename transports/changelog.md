## ✨ Features

- **Canonical Model Names on Histograms** - `/api/logs/histogram/models` and `/api/logs/histogram/cost` return `canonical_model_names`, a map from each model key to the `model_name` set on the alias it resolved through. Clients can label provider-specific IDs, such as Bedrock model IDs, without their own mapping.

## 🐞 Fixed

- **Repeated Passthrough Request Headers** - Passthrough requests forward every value of a header the client repeats instead of only the first (thanks [@Zzzisey](https://github.com/Zzzisey)!)
