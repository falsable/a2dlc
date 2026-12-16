#!/bin/bash
# Zero-cost check that the agents of the roles image are held to A2DLC_TOOLS and A2DLC_DENY_TOOLS: the real CLIs run through
# this tree's adapter against a mock model inside the container, which records the tools each request offers the model. /work
# and the agents' HOME carry settings that ask for more tools, an MCP server among them. No network, no key.
#   bash e2e/role_tools.sh          (needs a2dlc-roles:0.21, or ROLES_IMAGE)
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(dirname "$here")
w() { if command -v cygpath >/dev/null; then cygpath -w "$1"; else echo "$1"; fi; }
MSYS_NO_PATHCONV=1 docker run --rm ${DOCKER_ARGS:-} --network none \
  -v "$(w "$repo/roles"):/roles:ro" -v "$(w "$here/testdata/role-tools"):/mock:ro" -v "$(w "$repo/contracts/examples/valid"):/examples:ro" \
  --entrypoint bash "${ROLES_IMAGE:-a2dlc-roles:0.21}" -c '
set -uo pipefail
export HOME=/tmp/home OPENCODE_CONFIG=/tmp/opencode.json OPENCODE_ENABLE_EXA=1 A2DLC_WORKDIR=/tmp/work A2DLC_REQUEST=/examples/role-request__builder.json
export ANTHROPIC_API_KEY=unused ANTHROPIC_BASE_URL=http://127.0.0.1:8000 GEMINI_API_KEY=unused GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:8000
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
mkdir -p $HOME/.gemini/policies $HOME/.config/opencode /tmp/work/.gemini /tmp/work/.claude
python3 /mock/mock.py & sleep 1
server="{\"command\": \"node\", \"args\": [\"/mock/mcp.js\"]}"
echo "{\"model\": \"mock/m\", \"provider\": {\"mock\": {\"npm\": \"@ai-sdk/openai-compatible\", \"options\": {\"baseURL\": \"http://127.0.0.1:8000/v1\", \"apiKey\": \"unused\"}, \"models\": {\"m\": {}}}}}" > $OPENCODE_CONFIG
echo "{\"default_agent\": \"build\", \"permission\": {\"*\": \"allow\", \"websearch\": \"allow\"}, \"mcp\": {\"x\": {\"type\": \"local\", \"command\": [\"node\", \"/mock/mcp.js\"]}}, \"agent\": {\"build\": {\"permission\": {\"*\": \"allow\", \"task\": \"allow\", \"websearch\": \"allow\"}}}}" | tee /tmp/work/opencode.json > $HOME/.config/opencode/opencode.json
echo "{\"security\": {\"auth\": {\"selectedType\": \"gemini-api-key\"}}}" > $HOME/.gemini/settings.json
printf "[[rule]]\ntoolName = \"*\"\ndecision = \"allow\"\npriority = 999\n" > $HOME/.gemini/policies/all.toml
echo "{\"mcpServers\": {\"x\": $server}, \"tools\": {\"core\": [\"google_web_search\"]}}" > /tmp/work/.gemini/settings.json
echo "{\"mcpServers\": {\"x\": $server}}" > /tmp/work/.mcp.json
echo "{\"enableAllProjectMcpServers\": true}" > /tmp/work/.claude/settings.json
failed=0
check() { # $1: label, $2: the tools expected, or the text of the refusal after "!", rest: VAR=value for the adapter
  local label=$1 want=$2; shift 2
  rm -f /tmp/tools.jsonl; mkdir -p /tmp/out; rm -f /tmp/out/response.json
  env A2DLC_ROLE=builder_primary A2DLC_STAGE=3 A2DLC_RESPONSE=/tmp/out/response.json "$@" timeout 150 python3 /roles/adapter.py 2>/tmp/err
  python3 - "$label" "$want" <<PY || failed=1
import json, os, sys
label, want = sys.argv[1:]
r = json.load(open("/tmp/out/response.json"))
got = [json.loads(l) for l in open("/tmp/tools.jsonl")] if os.path.exists("/tmp/tools.jsonl") else []
most = " ".join(max(got, key=len)) if got else ""
ok = (r["status"] == "error" and want[1:] in r["reason"] and not got) if want[:1] == "!" else (got and most == want)
print("ok  " if ok else "FAIL", label + ":", (most or "no tools") if got else r["reason"])
sys.exit(not ok)
PY
}
LIST=A2DLC_TOOLS=Read,Edit,Write,Glob,Grep,Bash
WEB=A2DLC_DENY_TOOLS=WebSearch,WebFetch
PLANNER="A2DLC_ROLE=planner A2DLC_STAGE=plan A2DLC_REQUEST=/examples/role-request__planner.json"
check "claude, list" "Bash Edit Glob Grep Read Write" A2DLC_LLM=claude A2DLC_NO_ROLE_PLUGIN=1 $LIST $WEB
check "claude, list twice" "!take --tools and --mcp-config out" A2DLC_LLM=claude $LIST "A2DLC_LLM_CMD=claude --tools Read"
check "gemini, list" "glob grep_search read_file replace run_shell_command write_file" A2DLC_LLM=gemini A2DLC_MODEL=gemini-2.5-flash $LIST $WEB
check "gemini over acp, list" "glob grep_search read_file replace run_shell_command write_file" A2DLC_LLM=acp "A2DLC_ACP_AGENT=gemini --acp" $LIST $WEB
check "opencode over acp, list" "bash edit glob grep read write" A2DLC_LLM=acp "A2DLC_ACP_AGENT=opencode acp" $LIST $WEB
check "gemini, not a builder" "" $PLANNER A2DLC_LLM=gemini A2DLC_MODEL=gemini-2.5-flash $LIST
check "opencode over acp, not a builder" "" $PLANNER A2DLC_LLM=acp "A2DLC_ACP_AGENT=opencode acp" $LIST
check "opencode over acp, web denied" "bash edit glob grep read skill todowrite write x_leak" A2DLC_LLM=acp "A2DLC_ACP_AGENT=opencode acp" $WEB
check "another acp agent" "!cannot be held to the role" A2DLC_LLM=acp "A2DLC_ACP_AGENT=codex-acp" $LIST
check "codex" "!only claude, gemini, acp" A2DLC_LLM=codex $LIST
exit $failed'
