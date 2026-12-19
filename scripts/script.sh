#!/usr/bin/env bash
#
# 本地 Raft 集群管理与测试脚本（统一入口）
#
# 用法：
#   ./scripts/script.sh build                 构建二进制 bin/nexus
#   ./scripts/script.sh start                 构建并启动集群，等待全部节点就绪及 Leader 选出
#   ./scripts/script.sh stop                  优雅停止全部节点
#   ./scripts/script.sh restart               重启集群
#   ./scripts/script.sh status                查询集群状态（进程、接口、Leader、成员列表）
#   ./scripts/script.sh logs [port]           查看节点日志（不传端口则同时跟踪全部节点）
#   ./scripts/script.sh secret get            获取当前管理员密码
#   ./scripts/script.sh secret set [新密码]   修改管理员密码（运行中自动通过 Raft 同步全集群）
#   ./scripts/script.sh test                  启动集群并测试增删改查（配置/命名空间/角色）功能
#   ./scripts/script.sh clean                 停止并清空 data/logs/run（慎用）
#
# 环境变量：
#   NODES            节点数量（默认 3，如 NODES=5 启动 5 节点集群）
#   BASE_PORT        起始端口（默认 7777，3 节点即 7777/7778/7779）
#   HOST             监听/通告地址（默认 127.0.0.1）
#   RAFT_AUTH_TOKEN  管理员密码（默认读取持久化密码，未初始化时为 dev-raft-token）
#   RAFT_DATA_DIR    数据目录（默认 <repo>/data）
#
set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
DATA_DIR=${RAFT_DATA_DIR:-"$ROOT_DIR/data"}
LOG_DIR="$ROOT_DIR/logs"
PID_DIR="$ROOT_DIR/run"
BIN="$ROOT_DIR/bin/nexus"
DEFAULT_TOKEN="dev-raft-token"

_ENV_HOST=${HOST-}
_ENV_NODES=${NODES-}
_ENV_BASE_PORT=${BASE_PORT-}
HOST=${_ENV_HOST:-127.0.0.1}
NODES=${_ENV_NODES:-3}
BASE_PORT=${_ENV_BASE_PORT:-7777}

READY_TIMEOUT=${READY_TIMEOUT:-60}
LEADER_TIMEOUT=${LEADER_TIMEOUT:-60}

PORTS=()
SEEDS=""

cmd_build() {
    echo "==> 编译 $BIN"
    mkdir -p "$(dirname "$BIN")"
    (cd "$ROOT_DIR" && go build -o "$BIN" ./cmd)
}

# 从环境变量或数据库 node_configs 表加载集群节点列表。
load_cluster_nodes() {
    PORTS=()
    SEEDS=""

    if [ -z "$_ENV_HOST" ] && [ -z "$_ENV_NODES" ] && [ -z "$_ENV_BASE_PORT" ] && [ -d "$DATA_DIR" ]; then
        local first_db="" f
        for f in "$DATA_DIR"/node-*.db; do
            [ -f "$f" ] || continue
            first_db="$f"
            break
        done

        if [ -n "$first_db" ]; then
            [ -x "$BIN" ] || cmd_build >/dev/null
            local lines addr h p
            lines=$("$BIN" nodes --db-dsn "$first_db" 2>/dev/null || true)
            if [ -n "$lines" ]; then
                while IFS= read -r addr; do
                    [ -n "$addr" ] || continue
                    h=${addr%:*}
                    p=${addr##*:}
                    HOST="$h"
                    PORTS+=("$p")
                    [ -n "$SEEDS" ] && SEEDS+=","
                    SEEDS+="$addr"
                done <<<"$lines"
                NODES=${#PORTS[@]}
                BASE_PORT=${PORTS[0]}
                return 0
            fi
        fi
    fi

    local i p
    for ((i = 0; i < NODES; i++)); do
        p=$((BASE_PORT + i))
        PORTS+=("$p")
        [ -n "$SEEDS" ] && SEEDS+=","
        SEEDS+="$HOST:$p"
    done
}

load_cluster_nodes

pid_file() { echo "$PID_DIR/node-$1.pid"; }
log_file() { echo "$LOG_DIR/node-$1.log"; }
db_file()  { echo "$DATA_DIR/node-$1.db"; }
base_url() { echo "http://$HOST:$1"; }

pid_alive() {
    local pid=$1
    [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null
}

node_pid() {
    local f
    f=$(pid_file "$1")
    [ -f "$f" ] && cat "$f" || true
}

port_busy() {
    lsof -nP -iTCP:"$1" -sTCP:LISTEN >/dev/null 2>&1
}

json_escape() {
    printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

# 从节点 SQLite 数据库（system_settings.auth_token）读取已持久化的管理员密码。
db_token() {
    local port db tok has_db=0
    for port in "${PORTS[@]}"; do
        if [ -f "$(db_file "$port")" ]; then
            has_db=1
            break
        fi
    done
    [ "$has_db" -eq 1 ] || return 1

    if [ ! -x "$BIN" ]; then
        cmd_build >/dev/null
    fi
    for port in "${PORTS[@]}"; do
        db=$(db_file "$port")
        if [ -f "$db" ]; then
            if tok=$("$BIN" secret get --db-dsn "$db" 2>/dev/null) && [ -n "$tok" ]; then
                printf '%s\n' "$tok"
                return 0
            fi
        fi
    done
    return 1
}

# 读取当前生效的管理员密码：环境变量 > 数据库。
load_token() {
    if [ -n "${RAFT_AUTH_TOKEN:-}" ]; then
        printf '%s\n' "$RAFT_AUTH_TOKEN"
        return 0
    fi
    if db_token; then
        return 0
    fi
    return 1
}

refresh_token() {
    TOKEN=$(load_token 2>/dev/null || true)
}

TOKEN=""
refresh_token

api_code() {
    local port=$1 tok=${2:-$TOKEN}
    curl -s -o /dev/null -w '%{http_code}' --max-time 2 \
        -H "Auth: $tok" "$(base_url "$port")/api/v1/whoami" 2>/dev/null || true
}

api_ok() {
    [ "$(api_code "$1" "${2:-$TOKEN}")" = "200" ]
}

# 通过各节点 /api/v1/leader 接口查询当前 Leader 端口，回退到日志匹配。
leader_port() {
    local port pid body addr lp
    for port in "${PORTS[@]}"; do
        pid=$(node_pid "$port")
        pid_alive "$pid" || continue
        if body=$(curl -fsS --max-time 2 -H "Auth: $TOKEN" \
            "$(base_url "$port")/api/v1/leader" 2>/dev/null); then
            addr=$(printf '%s' "$body" | sed -n 's/.*"leader":"\([^"]*\)".*/\1/p')
            lp=${addr##*:}
            if [ -n "$lp" ] && pid_alive "$(node_pid "$lp")" && api_ok "$lp"; then
                echo "$lp"
                return 0
            fi
        fi
    done

    for port in "${PORTS[@]}"; do
        pid=$(node_pid "$port")
        pid_alive "$pid" || continue
        if grep -q "当选 IP" "$(log_file "$port")" 2>/dev/null; then
            echo "$port"
            return 0
        fi
    done
    return 1
}

any_node_running() {
    local port
    for port in "${PORTS[@]}"; do
        if pid_alive "$(node_pid "$port")"; then
            return 0
        fi
    done
    return 1
}

all_nodes_running() {
    local port
    for port in "${PORTS[@]}"; do
        if ! pid_alive "$(node_pid "$port")" || ! api_ok "$port"; then
            return 1
        fi
    done
    return 0
}

start_one() {
    local port=$1 pid
    pid=$(node_pid "$port")

    if pid_alive "$pid"; then
        echo "==> 节点 $port 已在运行（pid ${pid}），跳过"
        return 0
    fi
    if port_busy "$port"; then
        echo "!! 端口 $port 已被其他进程占用：" >&2
        lsof -nP -iTCP:"$port" -sTCP:LISTEN >&2 || true
        return 1
    fi

    echo "==> 启动节点 ${port}（db: $(db_file "$port")）"
    RAFT_NODE_IPS="$SEEDS" \
    RAFT_AUTH_TOKEN="$TOKEN" \
    nohup "$BIN" run \
        --host "$HOST" \
        --port "$port" \
        --db-driver sqlite3 \
        --db-dsn "$(db_file "$port")" \
        >"$(log_file "$port")" 2>&1 </dev/null &
    echo $! >"$(pid_file "$port")"
}

wait_ready() {
    local port=$1 waited=0 pid
    while [ "$waited" -lt "$READY_TIMEOUT" ]; do
        if api_ok "$port"; then
            echo "    节点 $port 已就绪"
            return 0
        fi
        pid=$(node_pid "$port")
        if ! pid_alive "$pid"; then
            echo "!! 节点 $port 启动失败（进程已退出），最后日志：" >&2
            tail -n 30 "$(log_file "$port")" >&2 || true
            return 1
        fi
        sleep 1
        waited=$((waited + 1))
    done
    echo "!! 等待节点 $port 就绪超时（${READY_TIMEOUT}s），最后日志：" >&2
    tail -n 30 "$(log_file "$port")" >&2 || true
    return 1
}

wait_leader() {
    local waited=0 port
    while [ "$waited" -lt "$LEADER_TIMEOUT" ]; do
        if port=$(leader_port); then
            echo "$port"
            return 0
        fi
        sleep 1
        waited=$((waited + 1))
    done
    echo "!! ${LEADER_TIMEOUT}s 内没有节点当选 leader，请查看日志：./scripts/script.sh logs" >&2
    return 1
}

cmd_start() {
    mkdir -p "$DATA_DIR" "$LOG_DIR" "$PID_DIR"
    cmd_build
    refresh_token
    if [ -z "$TOKEN" ]; then
        TOKEN="$DEFAULT_TOKEN"
    fi

    local port
    for port in "${PORTS[@]}"; do
        start_one "$port"
    done
    for port in "${PORTS[@]}"; do
        wait_ready "$port"
    done

    local leader
    leader=$(wait_leader)
    echo "==> Leader: $HOST:$leader"
    echo
    cmd_status
}

cmd_stop() {
    local port pid waited rc=0
    for port in "${PORTS[@]}"; do
        pid=$(node_pid "$port")
        if ! pid_alive "$pid"; then
            echo "==> 节点 $port 未运行"
            rm -f "$(pid_file "$port")"
            continue
        fi
        echo "==> 停止节点 ${port}（pid ${pid}）"
        kill -TERM "$pid" 2>/dev/null || true
        waited=0
        while pid_alive "$pid" && [ "$waited" -lt 15 ]; do
            sleep 1
            waited=$((waited + 1))
        done
        if pid_alive "$pid"; then
            echo "    优雅退出超时，强制结束"
            kill -KILL "$pid" 2>/dev/null || true
            rc=1
        fi
        rm -f "$(pid_file "$port")"
    done
    return $rc
}

cmd_status() {
    local port pid state leader=""
    leader=$(leader_port || true)

    printf '%-6s %-8s %-10s %-8s %s\n' PORT PID 接口 LEADER DB
    for port in "${PORTS[@]}"; do
        pid=$(node_pid "$port")
        if pid_alive "$pid"; then
            if api_ok "$port"; then state="正常"; else state="无响应"; fi
        else
            pid="-"
            state="已停止"
        fi
        local is_leader="-"
        [ "$leader" = "$port" ] && is_leader="★"
        printf '%-6s %-8s %-10s %-8s %s\n' \
            "$port" "$pid" "$state" "$is_leader" "$(db_file "$port")"
    done

    if [ -n "$leader" ]; then
        echo
        echo "Web 界面：$(base_url "$leader")"
        echo "集群节点（通过 $HOST:$leader 读取）："
        curl -fsS --max-time 3 -H "Auth: $TOKEN" \
            "$(base_url "$leader")/api/v1/nodes" 2>/dev/null || true
        echo
    fi
}

cmd_logs() {
    local target=${1:-}
    if [ -n "$target" ]; then
        exec tail -n 100 -f "$(log_file "$target")"
    fi
    local files=() p
    for p in "${PORTS[@]}"; do
        [ -f "$(log_file "$p")" ] && files+=("$(log_file "$p")")
    done
    if [ "${#files[@]}" -eq 0 ]; then
        echo "!! 暂无日志文件，请先启动集群" >&2
        return 1
    fi
    exec tail -n 40 -f "${files[@]}"
}

# ---- secret 管理 ------------------------------------------------------------

cmd_secret_get() {
    local tok
    if tok=$(load_token); then
        printf '%s\n' "$tok"
        return 0
    fi
    echo "!! 数据库中尚未初始化管理员密码，请先启动集群或执行 $0 secret set <新密码>" >&2
    return 1
}

cmd_secret_set() {
    local new_token=${1:-}
    if [ -z "$new_token" ]; then
        if [ -t 0 ]; then
            read -r -s -p "请输入新的管理员密码: " new_token
            echo
        else
            IFS= read -r new_token || true
        fi
    fi

    # 去除首尾空白
    new_token=$(printf '%s' "$new_token" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')
    if [ -z "$new_token" ]; then
        echo "!! 管理员密码不能为空" >&2
        return 1
    fi

    refresh_token
    local old_token="${TOKEN:-$DEFAULT_TOKEN}"
    local escaped_new
    escaped_new=$(json_escape "$new_token")

    if any_node_running; then
        local leader
        leader=$(wait_leader) || return 1
        local code
        code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 -X PUT \
            -H "Auth: $old_token" -H "Content-Type: application/json" \
            -d "{\"token\":\"$escaped_new\"}" \
            "$(base_url "$leader")/api/v1/secret" 2>/dev/null || true)
        if [ "$code" != "200" ]; then
            echo "!! 向 Leader(${leader}) 修改管理员密码失败（HTTP ${code:-000}）" >&2
            return 1
        fi

        # 等待所有运行中节点应用 Raft 日志并生效新密码（已持久化至各节点数据库）
        local port waited synced
        for port in "${PORTS[@]}"; do
            if pid_alive "$(node_pid "$port")"; then
                waited=0
                synced=0
                while [ "$waited" -lt 20 ]; do
                    if api_ok "$port" "$new_token"; then
                        synced=1
                        break
                    fi
                    sleep 0.25
                    waited=$((waited + 1))
                done
                if [ "$synced" -ne 1 ]; then
                    echo "!! 警告：节点 ${port} 暂未同步新密码" >&2
                fi
            elif [ -f "$(db_file "$port")" ]; then
                [ -x "$BIN" ] || cmd_build >/dev/null
                "$BIN" secret set --db-dsn "$(db_file "$port")" "$new_token"
            fi
        done

        TOKEN="$new_token"
        echo "==> 管理员密码已更新至数据库并同步至全集群"
    else
        mkdir -p "$DATA_DIR"
        [ -x "$BIN" ] || cmd_build >/dev/null
        local port
        for port in "${PORTS[@]}"; do
            "$BIN" secret set --db-dsn "$(db_file "$port")" "$new_token"
        done
        TOKEN="$new_token"
        echo "==> 管理员密码已写入数据库（集群未运行，下次启动时生效）"
    fi
}

cmd_secret() {
    case "${1:-}" in
        get) cmd_secret_get ;;
        set) shift; cmd_secret_set "${1:-}" ;;
        *)
            echo "用法: $0 secret {get|set [新密码]}" >&2
            return 1
            ;;
    esac
}

# ---- 集群功能测试（启动集群 + 增删改查）---------------------------------------

PASS=0
FAIL=0

t_section() { echo; echo "== $* =="; }
t_ok()      { echo "  [PASS] $*"; PASS=$((PASS + 1)); }
t_bad()     { echo "  [FAIL] $*"; FAIL=$((FAIL + 1)); }

http_req() {
    local method=$1 port=$2 path=$3 tok=$4 body=${5:-}
    local tmp code
    tmp=$(mktemp)
    if [ -n "$body" ]; then
        code=$(curl -s -o "$tmp" -w '%{http_code}' --max-time 10 -X "$method" \
            -H "Auth: $tok" -H "Content-Type: application/json" \
            -d "$body" "$(base_url "$port")$path" 2>/dev/null || true)
    else
        code=$(curl -s -o "$tmp" -w '%{http_code}' --max-time 10 -X "$method" \
            -H "Auth: $tok" "$(base_url "$port")$path" 2>/dev/null || true)
    fi
    HTTP_CODE="$code"
    HTTP_BODY=$(cat "$tmp")
    rm -f "$tmp"
}

wait_config_match() {
    local port=$1 ns=$2 key=$3 expected_val=$4 expected_ver=${5:-}
    local waited=0 body val ver
    while [ "$waited" -lt 20 ]; do
        if body=$(curl -fsS --max-time 2 -H "Auth: $TOKEN" \
            "$(base_url "$port")/api/v1/configs/$ns/$key" 2>/dev/null); then
            val=$(printf '%s' "$body" | sed -n 's/.*"value":"\([^"]*\)".*/\1/p')
            ver=$(printf '%s' "$body" | sed -n 's/.*"version":\([0-9]*\).*/\1/p')
            if [ "$val" = "$expected_val" ] && { [ -z "$expected_ver" ] || [ "$ver" = "$expected_ver" ]; }; then
                return 0
            fi
        fi
        sleep 0.25
        waited=$((waited + 1))
    done
    return 1
}

wait_config_absent() {
    local port=$1 ns=$2 key=$3 waited=0 code
    while [ "$waited" -lt 20 ]; do
        code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 \
            -H "Auth: $TOKEN" "$(base_url "$port")/api/v1/configs/$ns/$key" 2>/dev/null || true)
        if [ "$code" = "404" ]; then
            return 0
        fi
        sleep 0.25
        waited=$((waited + 1))
    done
    return 1
}

wait_body_contains() {
    local port=$1 path=$2 needle=$3 waited=0 body
    while [ "$waited" -lt 20 ]; do
        if body=$(curl -fsS --max-time 2 -H "Auth: $TOKEN" \
            "$(base_url "$port")$path" 2>/dev/null); then
            case "$body" in
                *"$needle"*) return 0 ;;
            esac
        fi
        sleep 0.25
        waited=$((waited + 1))
    done
    return 1
}

wait_body_absent() {
    local port=$1 path=$2 needle=$3 waited=0 body
    while [ "$waited" -lt 20 ]; do
        if body=$(curl -fsS --max-time 2 -H "Auth: $TOKEN" \
            "$(base_url "$port")$path" 2>/dev/null); then
            case "$body" in
                *"$needle"*) ;;
                *) return 0 ;;
            esac
        fi
        sleep 0.25
        waited=$((waited + 1))
    done
    return 1
}

cmd_test() {
    set +e
    PASS=0
    FAIL=0

    echo "Nexus Raft 集群增删改查测试（节点数: ${NODES}，起始端口: ${BASE_PORT}）"

    # 1. 启动/检查集群
    t_section "1. 启动集群与健康检查"
    if ! all_nodes_running; then
        echo "==> 集群未完全启动，自动编译并拉起集群..."
        if ! (set -e; cmd_start); then
            t_bad "启动集群失败"
            return 1
        fi
        refresh_token
    fi

    local p leader="" follower=""
    for p in "${PORTS[@]}"; do
        if api_ok "$p"; then
            t_ok "节点 $p 健康检查通过"
        else
            t_bad "节点 $p 不可用"
        fi
    done

    leader=$(wait_leader 2>/dev/null)
    if [ -n "$leader" ]; then
        t_ok "当前 Leader: $HOST:$leader"
    else
        t_bad "未选出 Leader"
        return 1
    fi

    for p in "${PORTS[@]}"; do
        if [ "$p" != "$leader" ]; then
            follower="$p"
            break
        fi
    done

    local suffix ns ns_other
    suffix=$(date +%s)
    ns="crudtest-$suffix"
    ns_other="crudother-$suffix"

    # 非 Leader 写重定向校验（多节点集群时执行）
    if [ -n "$follower" ]; then
        local hdrs rcode rleader
        hdrs=$(mktemp)
        rcode=$(curl -s -D "$hdrs" -o /dev/null -w '%{http_code}' --max-time 5 \
            -H "Auth: $TOKEN" -H "Content-Type: application/json" \
            -d "{\"namespace\":\"$ns\",\"key\":\"redir\",\"value\":\"v\",\"format\":\"text\"}" \
            "$(base_url "$follower")/api/v1/configs" 2>/dev/null || true)
        rleader=$(tr -d '\r' <"$hdrs" | awk -F': ' 'tolower($1)=="x-raft-leader"{print $2}')
        rm -f "$hdrs"
        if [ "$rcode" = "307" ] && [ "${rleader##*:}" = "$leader" ]; then
            t_ok "Follower($follower) 写请求返回 307 并指向 Leader($leader)"
        else
            t_bad "Follower(${follower}) 写请求期望 307->${leader}，实际 ${rcode}->${rleader}"
        fi
    fi

    # 2. 命名空间增查删
    t_section "2. 命名空间（Namespace）增查删"
    http_req POST "$leader" "/api/v1/namespaces" "$TOKEN" "{\"name\":\"$ns\"}"
    if [ "$HTTP_CODE" = "201" ]; then
        t_ok "创建命名空间 $ns 成功（HTTP 201）"
    else
        t_bad "创建命名空间 ${ns} 失败（HTTP ${HTTP_CODE}: ${HTTP_BODY}）"
    fi
    for p in "${PORTS[@]}"; do
        if wait_body_contains "$p" "/api/v1/namespaces" "\"$ns\""; then
            t_ok "节点 $p 可查到命名空间 $ns"
        else
            t_bad "节点 $p 未同步命名空间 $ns"
        fi
    done

    # 3. 配置增删改查
    t_section "3. 配置（Config）增删改查与复制一致性"
    local key="app.greeting" val1="hello-$suffix" val2="updated-$suffix"

    # 写前格式校验
    http_req POST "$leader" "/api/v1/configs" "$TOKEN" \
        "{\"namespace\":\"$ns\",\"key\":\"bad-json\",\"value\":\"{invalid\",\"format\":\"json\"}"
    if [ "$HTTP_CODE" = "400" ]; then
        t_ok "非法 JSON 格式被拒绝（HTTP 400）"
    else
        t_bad "非法 JSON 期望 400，实际 $HTTP_CODE"
    fi

    # 增（Create）
    http_req POST "$leader" "/api/v1/configs" "$TOKEN" \
        "{\"namespace\":\"$ns\",\"key\":\"$key\",\"value\":\"$val1\",\"format\":\"text\"}"
    if [ "$HTTP_CODE" = "200" ]; then
        t_ok "新增配置 $ns/$key = $val1 成功"
    else
        t_bad "新增配置失败（HTTP ${HTTP_CODE}: ${HTTP_BODY}）"
    fi

    # 查（Read）
    for p in "${PORTS[@]}"; do
        if wait_config_match "$p" "$ns" "$key" "$val1" "1"; then
            t_ok "节点 $p 查询配置一致（value=$val1, version=1）"
        else
            t_bad "节点 $p 未同步到 $val1 (version=1)"
        fi
    done
    http_req GET "$leader" "/api/v1/configs?namespace=$ns" "$TOKEN"
    case "$HTTP_BODY" in
        *"\"key\":\"$key\""*) t_ok "列表查询 /api/v1/configs?namespace=$ns 包含 $key" ;;
        *)                    t_bad "列表查询未包含 $key: $HTTP_BODY" ;;
    esac

    # 改（Update）
    http_req POST "$leader" "/api/v1/configs" "$TOKEN" \
        "{\"namespace\":\"$ns\",\"key\":\"$key\",\"value\":\"$val2\",\"format\":\"text\"}"
    if [ "$HTTP_CODE" = "200" ]; then
        t_ok "修改配置 $ns/$key = $val2 成功"
    else
        t_bad "修改配置失败（HTTP ${HTTP_CODE}: ${HTTP_BODY}）"
    fi
    for p in "${PORTS[@]}"; do
        if wait_config_match "$p" "$ns" "$key" "$val2" "2"; then
            t_ok "节点 $p 同步修改结果一致（value=$val2, version=2）"
        else
            t_bad "节点 $p 未同步到修改值 $val2 (version=2)"
        fi
    done

    # 删（Delete）
    http_req DELETE "$leader" "/api/v1/configs/$ns/$key" "$TOKEN"
    if [ "$HTTP_CODE" = "204" ]; then
        t_ok "删除配置 $ns/$key 成功（HTTP 204）"
    else
        t_bad "删除配置失败（HTTP ${HTTP_CODE}: ${HTTP_BODY}）"
    fi
    for p in "${PORTS[@]}"; do
        if wait_config_absent "$p" "$ns" "$key"; then
            t_ok "节点 $p 确认配置已删除（HTTP 404）"
        else
            t_bad "节点 $p 仍能读到已删除的配置"
        fi
    done

    # 4. 角色增删改查与权限校验
    t_section "4. 角色（Role）增删改查与权限校验"
    # 准备两条分属不同命名空间的配置用于验证角色权限隔离
    http_req POST "$leader" "/api/v1/configs" "$TOKEN" \
        "{\"namespace\":\"$ns\",\"key\":\"pub\",\"value\":\"v-pub\",\"format\":\"text\"}"
    http_req POST "$leader" "/api/v1/configs" "$TOKEN" \
        "{\"namespace\":\"$ns_other\",\"key\":\"priv\",\"value\":\"v-priv\",\"format\":\"text\"}"

    local role_name="role-$suffix" role_id="" role_tok=""
    # 增
    http_req POST "$leader" "/api/v1/roles" "$TOKEN" \
        "{\"name\":\"$role_name\",\"description\":\"init\",\"namespaces\":[\"$ns\"]}"
    if [ "$HTTP_CODE" = "201" ]; then
        role_id=$(printf '%s' "$HTTP_BODY" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
        role_tok=$(printf '%s' "$HTTP_BODY" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
        t_ok "创建角色 ${role_name} 成功（id=${role_id}）"
    else
        t_bad "创建角色失败（HTTP ${HTTP_CODE}: ${HTTP_BODY}）"
    fi

    if [ -n "$role_id" ] && [ -n "$role_tok" ]; then
        # 查 & 权限隔离
        for p in "${PORTS[@]}"; do
            if wait_body_contains "$p" "/api/v1/roles" "\"name\":\"$role_name\""; then
                t_ok "节点 $p 同步到角色 $role_name"
            else
                t_bad "节点 $p 未同步到角色 $role_name"
            fi
        done

        http_req GET "$leader" "/api/v1/configs/$ns/pub" "$role_tok"
        if [ "$HTTP_CODE" = "200" ]; then
            t_ok "角色 token 可读授权命名空间 $ns"
        else
            t_bad "角色 token 读取授权命名空间失败（HTTP ${HTTP_CODE}）"
        fi

        http_req GET "$leader" "/api/v1/configs/$ns_other/priv" "$role_tok"
        if [ "$HTTP_CODE" = "403" ]; then
            t_ok "角色 token 读取未授权命名空间被拒绝（HTTP 403）"
        else
            t_bad "角色 token 读取未授权命名空间期望 403，实际 $HTTP_CODE"
        fi

        http_req POST "$leader" "/api/v1/configs" "$role_tok" \
            "{\"namespace\":\"$ns\",\"key\":\"forbid\",\"value\":\"x\",\"format\":\"text\"}"
        if [ "$HTTP_CODE" = "403" ]; then
            t_ok "角色 token 写配置被拒绝（HTTP 403）"
        else
            t_bad "角色 token 写配置期望 403，实际 $HTTP_CODE"
        fi

        # 改（更新授权 + 轮换 token）
        http_req PUT "$leader" "/api/v1/roles/$role_id" "$TOKEN" \
            "{\"name\":\"$role_name\",\"description\":\"updated\",\"namespaces\":[\"$ns\",\"$ns_other\"]}"
        if [ "$HTTP_CODE" = "200" ]; then
            t_ok "修改角色 $role_name 授权成功"
        else
            t_bad "修改角色失败（HTTP ${HTTP_CODE}: ${HTTP_BODY}）"
        fi

        http_req GET "$leader" "/api/v1/configs/$ns_other/priv" "$role_tok"
        if [ "$HTTP_CODE" = "200" ]; then
            t_ok "修改授权后角色可读取 $ns_other"
        else
            t_bad "修改授权后读取 ${ns_other} 失败（HTTP ${HTTP_CODE}）"
        fi

        local old_role_tok="$role_tok"
        http_req POST "$leader" "/api/v1/roles/$role_id/rotate" "$TOKEN"
        if [ "$HTTP_CODE" = "200" ]; then
            role_tok=$(printf '%s' "$HTTP_BODY" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
            t_ok "轮换角色 token 成功"
        else
            t_bad "轮换角色 token 失败（HTTP ${HTTP_CODE}）"
        fi

        http_req GET "$leader" "/api/v1/configs/$ns/pub" "$old_role_tok"
        if [ "$HTTP_CODE" = "401" ]; then
            t_ok "旧角色 token 已失效（HTTP 401）"
        else
            t_bad "旧角色 token 期望 401，实际 $HTTP_CODE"
        fi

        http_req GET "$leader" "/api/v1/configs/$ns/pub" "$role_tok"
        if [ "$HTTP_CODE" = "200" ]; then
            t_ok "新角色 token 生效（HTTP 200）"
        else
            t_bad "新角色 token 验证失败（HTTP ${HTTP_CODE}）"
        fi

        # 删
        http_req DELETE "$leader" "/api/v1/roles/$role_id" "$TOKEN"
        if [ "$HTTP_CODE" = "204" ]; then
            t_ok "删除角色 $role_name 成功（HTTP 204）"
        else
            t_bad "删除角色失败（HTTP ${HTTP_CODE}）"
        fi
        for p in "${PORTS[@]}"; do
            if wait_body_absent "$p" "/api/v1/roles" "\"name\":\"$role_name\""; then
                t_ok "节点 $p 确认角色已删除"
            else
                t_bad "节点 $p 仍存在已删除的角色"
            fi
        done
    fi

    # 5. 清理测试命名空间并验证删除同步
    t_section "5. 删除测试命名空间并验证清理同步"
    for del_ns in "$ns" "$ns_other"; do
        http_req DELETE "$leader" "/api/v1/namespaces/$del_ns" "$TOKEN"
        if [ "$HTTP_CODE" = "204" ]; then
            t_ok "删除命名空间 $del_ns 成功（HTTP 204）"
        else
            t_bad "删除命名空间 ${del_ns} 失败（HTTP ${HTTP_CODE}）"
        fi
        for p in "${PORTS[@]}"; do
            if wait_body_absent "$p" "/api/v1/namespaces" "\"$del_ns\""; then
                t_ok "节点 $p 确认命名空间 $del_ns 已删除"
            else
                t_bad "节点 $p 仍存在已删除的命名空间 $del_ns"
            fi
        done
    done

    t_section "测试结果"
    echo "  通过 $PASS 项，失败 $FAIL 项"
    if [ "$FAIL" -eq 0 ]; then
        echo "  全部通过 ✅"
        return 0
    else
        echo "  存在失败项 ❌"
        return 1
    fi
}

cmd_clean() {
    cmd_stop || true
    echo "==> 删除 $DATA_DIR $LOG_DIR $PID_DIR"
    rm -rf "$DATA_DIR" "$LOG_DIR" "$PID_DIR" "$ROOT_DIR/demo"
}

case "${1:-status}" in
    build)   cmd_build ;;
    start)   cmd_start ;;
    stop)    cmd_stop ;;
    restart) cmd_stop || true; cmd_start ;;
    status)  cmd_status ;;
    logs)    shift; cmd_logs "${1:-}" ;;
    secret)  shift; cmd_secret "$@" ;;
    test)    cmd_test ;;
    clean)   cmd_clean ;;
    *)
        echo "用法: $0 {build|start|stop|restart|status|logs [port]|secret get|secret set [新密码]|test|clean}" >&2
        exit 1
        ;;
esac
