#!/bin/sh
set -eu

source_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
bin_dir=${ASIDE_BIN_DIR:-"$HOME/.local/bin"}
skill_dir="$HOME/.agents/skills/aside"
codex_skills=${CODEX_HOME:-"$HOME/.codex"}/skills
claude_skills=${CLAUDE_CONFIG_DIR:-"$HOME/.claude"}/skills

set -- "$codex_skills" "$claude_skills"
if [ -n "${ASIDE_EXTRA_SKILLS_DIR:-}" ]; then
    set -- "$@" "$ASIDE_EXTRA_SKILLS_DIR"
fi

for parent do
    existing="$parent/aside"
    if [ -e "$existing" ] || [ -L "$existing" ]; then
        if ! [ "$existing" -ef "$skill_dir" ]; then
            echo "An Aside skill already exists at $existing. Choose which installation to keep." >&2
            exit 1
        fi
    fi
done

mkdir -p -- "$bin_dir" "$skill_dir" "$@"
stage=$(mktemp -d "$bin_dir/.aside-install.XXXXXX")
trap 'rm -rf -- "$stage"' EXIT
(cd "$source_dir" && CGO_ENABLED=0 go build -trimpath -o "$stage/aside" ./cmd/aside)
install -m 644 "$source_dir/skills/aside/SKILL.md" "$skill_dir/SKILL.md"
for parent do
    if [ ! -e "$parent/aside" ]; then
        ln -s "$skill_dir" "$parent/aside"
    fi
done
mv -f -- "$stage/aside" "$bin_dir/aside"
echo "Installed aside and its user-level skill. Run aside guide to read the debate protocol."
