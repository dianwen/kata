# Claude Code on Alpine: the bundled ripgrep is glibc-linked; use the apk one.
export USE_BUILTIN_RIPGREP=0
# Authentication is NOT baked into the image. Provide a key at runtime:
#   export ANTHROPIC_API_KEY=sk-ant-...      (or run `claude login`)
