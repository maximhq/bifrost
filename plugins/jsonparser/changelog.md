- fix: chat streams with several choices (`n` > 1) no longer mix the JSON of the choices
  <Warning>
  The exported `AccumulatedContent.Content` field changes from `*strings.Builder` to `map[int]*strings.Builder`, keyed by choice index. Go code that reads or sets the field must look up the builder of the choice it wants.
  </Warning>
- chore: upgraded core to v1.22.0 and framework to v1.19.0, and moved to Go 1.27.5
