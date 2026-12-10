[fix]: preserve compat chat parameters and resolve aliases before qualified lookup
- fix: compat - a configured `convert_decision_to_responses` is visible to the model-catalog resolver, which then counts a custom provider that allows only `responses` as able to serve a bare decision model (thanks [@Xytronix](https://github.com/Xytronix)!)
