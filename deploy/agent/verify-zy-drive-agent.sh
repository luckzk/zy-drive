#!/usr/bin/env bash
# verify-zy-drive-agent.sh — ZyDrive Agent 验证命令骨架（v0.34.0，DEPLOY-PLAN-v3 §5 N6）
#
# 在服务器上执行（或经 ssh），导入并启动服务之后跑：
#   TASK_ID=<任务 ID> ZY_DRIVE_AGENT_TOKEN=<令牌> bash verify-zy-drive-agent.sh
#
# 依次做：服务在跑 → health（含 0.34.0 / protocol 1）→ 无令牌 401 →
# 带令牌列任务（须有该任务）→ list 对照 → 手动触发一次 → 每 15 秒
# 轮询运行记录，最多等 5 分钟，出 Completed/Failed 即报结果退出；
# 超时报“运行中/未出结果”，由人看 journalctl。
# 含删除的计划按 v0.20.0 行为：剥掉删除、只跑非删除部分、记 DeferredDeletes，
# 不是直接失败。
set -euo pipefail

: "${TASK_ID:?用法：TASK_ID=<任务 ID> ZY_DRIVE_AGENT_TOKEN=<令牌> bash verify-zy-drive-agent.sh}"
: "${ZY_DRIVE_AGENT_TOKEN:?用法：TASK_ID=<任务 ID> ZY_DRIVE_AGENT_TOKEN=<令牌> bash verify-zy-drive-agent.sh}"
BASE="http://127.0.0.1:8080"
AUTH=(-H "Authorization: Bearer $ZY_DRIVE_AGENT_TOKEN")

echo "== 服务在跑 =="
systemctl is-active --quiet zy-drive-agent || { echo "服务没在跑。"; exit 1; }
systemctl status zy-drive-agent --no-pager | head -5

echo "== health（含 0.34.0 / protocol 1）=="
health="$(curl -fsS "$BASE/api/health")"
echo "$health"
echo "$health" | grep -q '"agentVersion":"0.34.0"' || { echo "health 里没有 0.34.0。"; exit 1; }
echo "$health" | grep -q '"protocolVersion":"1"' || { echo "health 里没有 protocol 1。"; exit 1; }

echo "== 无令牌访问 /api/jobs 应返回 401 =="
code="$(curl -s -o /dev/null -w '%{http_code}' "$BASE/api/jobs")"
[ "$code" = "401" ] || { echo "无令牌返回了 $code，不是 401：鉴权可能没开。"; exit 1; }
echo "无令牌 → 401，鉴权开着。"

echo "== 带令牌列任务（须有该任务）=="
jobs="$(curl -fsS "${AUTH[@]}" "$BASE/api/jobs")"
echo "$jobs" | grep -q "\"id\":\"$TASK_ID\"" || { echo "任务 $TASK_ID 不在 /api/jobs 里。"; exit 1; }
echo "任务 $TASK_ID 在列。"

echo "== list 对照（与 /api/jobs 的 ID 一致）=="
sudo -u zy-drive-agent /usr/local/bin/zy-drive-agent list --config-dir /var/lib/zy-drive-agent | tee /tmp/zy-agent-list.txt
grep -q "$TASK_ID" /tmp/zy-agent-list.txt || { echo "list 里没有任务 $TASK_ID。"; exit 1; }

echo "== 手动触发一次 =="
curl -fsS -X POST "${AUTH[@]}" "$BASE/api/jobs/$TASK_ID/run"

echo "== 轮询运行记录（每 15 秒，最多 5 分钟）=="
for i in $(seq 1 20); do
  sleep 15
  runs="$(curl -fsS "${AUTH[@]}" "$BASE/api/jobs/$TASK_ID/runs" || true)"
  status="$(echo "$runs" | grep -o '"status":"[a-z]*"' | head -1 || true)"
  echo "第 $i 次：$status"
  case "$status" in
    *completed*) echo "手动触发已完成。"; echo "$runs"; exit 0 ;;
    *failed*) echo "手动触发失败，记录如下："; echo "$runs"; exit 1 ;;
  esac
done
echo "5 分钟内未出结果：运行中或卡住了，看日志：journalctl -u zy-drive-agent -n 100"
exit 2
