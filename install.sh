#!/bin/sh
# Build aside into ~/.local/bin and install its skill where agent harnesses look for it.
#
#   ASIDE_BIN_DIR           where the binary goes (default ~/.local/bin)
#   ASIDE_EXTRA_SKILLS_DIR  one more skills directory to link the skill into
set -eu

source_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
bin_dir=${ASIDE_BIN_DIR:-"$HOME/.local/bin"}

# ~/.agents/skills is read by Pi, Grok Build, DeepSeek Harness and Antigravity.
# Claude Code and Codex read their own directories, which get a link.
skill_dir="$HOME/.agents/skills/aside"
set -- "${CLAUDE_CONFIG_DIR:-"$HOME/.claude"}/skills" "${CODEX_HOME:-"$HOME/.codex"}/skills"
if [ -n "${ASIDE_EXTRA_SKILLS_DIR:-}" ]; then
    set -- "$@" "$ASIDE_EXTRA_SKILLS_DIR"
fi

for parent do
    existing="$parent/aside"
    if [ -e "$existing" ] || [ -L "$existing" ]; then
        if ! [ "$existing" -ef "$skill_dir" ]; then
            echo "A different Aside skill already exists at $existing. Remove it or move it, then run this again." >&2
            exit 1
        fi
    fi
done

version=$(git -C "$source_dir" describe --tags --always --dirty 2>/dev/null || echo dev)
mkdir -p -- "$bin_dir" "$skill_dir" "$@"
stage=$(mktemp -d "$bin_dir/.aside-install.XXXXXX")
trap 'rm -rf -- "$stage"' EXIT
(cd "$source_dir" && CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/AlhasanIQ/aside/internal/hub.Version=$version" \
    -o "$stage/aside" ./cmd/aside)
install -m 644 "$source_dir/skills/aside/SKILL.md" "$skill_dir/SKILL.md"
for parent do
    if [ ! -e "$parent/aside" ]; then
        ln -s "$skill_dir" "$parent/aside"
    fi
done
mv -f -- "$stage/aside" "$bin_dir/aside"

echo "Installed aside $version in $bin_dir and its skill in $skill_dir."
case ":$PATH:" in
    *":$bin_dir:"*) ;;
    *) echo "Add $bin_dir to PATH so agents can run aside." ;;
esac
echo "Check a shell with: aside doctor"
