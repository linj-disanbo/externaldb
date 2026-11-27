#!/bin/bash
# 启动包内 MySQL（数据/端口/密码都在 .env），并确保 schema 已应用。
# 生产可以不用：把 .env 的 [mysql].dsn 指向已有实例，MYSQL_LOCAL_START=false 即可。
. .env

MY_COMPOSE="docker-compose -f ./env/mysql/docker-compose.yaml"
MYSQL_SCHEMA="./env/mysql/sql/schema.sql"
READY_TIMEOUT=${MYSQL_READY_TIMEOUT:-180}

# compose 文件在 env/mysql/ 下，docker-compose 从该目录读 .env，先同步一份
cp -f .env ./env/mysql/

exist_container=$(docker ps -a --format '{{.Names}}' | grep -w "${MYSQL_NAME}")
exist_port=$(netstat -tunlp 2>/dev/null | grep ":${MYSQL_PORT} ")

# 注意：docker-compose up -d 失败（拉不到镜像、端口占用、volume 权限等）必须立刻退出，
# 否则后面 exec 只会拿到一堆看不懂的 "No such container"。
start_mysql() {
    if ! ${MY_COMPOSE} up -d; then
        echo "!! ${MY_COMPOSE} up -d 失败（镜像拉不到 / 端口占用 / 数据目录不可写，见上面的报错）"
        exit 1
    fi
}

if [ -n "${exist_container}" ]; then
    echo "mysql 容器已存在（${MYSQL_NAME}），直接启动"
    start_mysql
elif [ -n "${exist_port}" ]; then
    echo "端口 ${MYSQL_PORT} 已被占用：如已有 MySQL，请把 .env 的 MYSQL_DSN 指向它并把 MYSQL_LOCAL_START=false"
    echo "退出运行"
    exit 1
else
    echo "mysql don't exist, to create mysql"
    if ! mkdir -p "${MYSQL_DIR}"; then
        echo "!! 无法创建数据目录 ${MYSQL_DIR}（换到当前用户可写路径，如 /home/<user>/mysql/data）"
        exit 1
    fi
    start_mysql
fi

# ready 判定用真实认证，不能用 mysqladmin ping：
# ping 在认证失败时也返回 0，而且初始化阶段官方 entrypoint 的临时 server 已经能用 socket 连上，
# 那一刻 root 还是空密码（密码在 docker_setup_db 里最后才设），此时用 .env 的密码去连必然 1045。
echo "waiting mysql ready ..."
ready=""
for i in $(seq 1 "${READY_TIMEOUT}"); do
    if docker exec "${MYSQL_NAME}" mysql -uroot -p"${MYSQL_ROOT_PASSWORD}" -e 'select 1' >/dev/null 2>&1; then
        echo "mysql ready (${i}s)"
        ready="yes"
        break
    fi
    sleep 1s
done

if [ -z "${ready}" ]; then
    echo "!! ${MYSQL_NAME} 在 ${READY_TIMEOUT}s 内没有就绪（初始化未完成，或 .env 的 MYSQL_ROOT_PASSWORD 与数据目录里的旧密码不一致）"
    echo "---- docker logs --tail 20 ${MYSQL_NAME} ----"
    docker logs --tail 20 "${MYSQL_NAME}" 2>&1 || true
    exit 1
fi

if [ -f "${MYSQL_SCHEMA}" ]; then
    echo "apply schema: ${MYSQL_SCHEMA}"
    if docker exec -i "${MYSQL_NAME}" mysql -uroot -p"${MYSQL_ROOT_PASSWORD}" "${MYSQL_DATABASE}" < "${MYSQL_SCHEMA}"; then
        echo "schema ok"
    else
        echo "!! schema 应用失败：可先看 'docker logs ${MYSQL_NAME}'，确认容器在跑后用 'make initMySQLSchema' 重试"
        exit 1
    fi
else
    echo "!! 未找到 ${MYSQL_SCHEMA}，跳过 schema"
fi
