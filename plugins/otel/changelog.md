- chore: upgraded core to v1.20.0 and framework to v1.17.0

- fix: report partial OTLP trace rejections over HTTP and gRPC [@wsj040303](https://github.com/wsj040303)
- refactor: `OtelPlugin.ExportStats()` is now keyed by profile index (`map[int]`) instead of `collector_url` (`map[string]`) and includes `RejectedSpans` and `PartialExports` [@wsj040303](https://github.com/wsj040303)
