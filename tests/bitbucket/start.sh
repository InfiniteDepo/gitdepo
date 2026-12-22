#!/usr/bin/env bash
# Copyright 2026 The gitdepo contributors. All rights reserved.
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Starts a throwaway Bitbucket Data Center test instance with PostgreSQL in Docker and waits until it runs.
# Usage: start.sh PREFIX PORT   (containers PREFIX-pg and PREFIX-bitbucket on network PREFIX-net, http://127.0.0.1:PORT)
#
# The licence is Atlassian's public "10 user Bitbucket Data Center license, expires in 3 hours", published for
# testing apps at https://developer.atlassian.com/platform/marketplace/timebomb-licenses-for-testing-server-apps/
# It is not a secret. The 3 hours count from the start of the instance.
set -euo pipefail

prefix=$1
port=$2
image=${BITBUCKET_IMAGE:-atlassian/bitbucket:10.2.11}
license='AAABrQ0ODAoPeNp9kVFvmzAQx9/9KSztLZIJZIu0RkJqA6yNViAK0G3d+uDApXgjNrKPbPn2dYG0a
6fuwS8+393v//O7vAMa8yN1PerOFrPZYn5GL+OczlzvI0m6/RZ0uisMaON7LgmURF5iwvfgVy3XW
pj6nGPDjRFcOqXaE4Pc1M61KEEayI8t9I+DNI6jTbC6uP73wd/FdafLmhsIOYL/yMDcOXM98p95Y
yn60wp97PvW769OpFHMRfMWagb6AHoV+svLs5x9LW4+sM+3t1ds6XpfRkw7jwcgEbSPugOSdVtTa
tGiUHK4mUwmSZqzT+mGrTdpWAT5Kk1YkUW24AcaLFBFt0eKNdARlUayVBVo2mr1E0qk32vE9sdiO
r1XzgvEaTN0MBg67hwaKioV0koY1GLbIdjJwlBUtOwMqr39KYfY1JZZclm+9jLEsmbEAZ4CBJvoI
o9Ctvz2CP2GrRHe6irkL6l+S5JFiW8Pm7suSfU9l8LwXkwIB2hUaxPmYPAUm/Q2bP315w5MGXL95
DmEZ839jFEE3SlNedvS6rTCkOjAm25YvOON3fMAVTj4nTAtAhRH4o+fI5MQ7xSh2mtA1bPJrq0WA
gIVAIGperR8m2N0fl/GfUUJfQnd+T1aX02kk'

docker network create "$prefix-net" > /dev/null
# the database password only exists inside this throwaway network
docker run -d --name "$prefix-pg" --network "$prefix-net" \
  -e POSTGRES_USER=bitbucket -e POSTGRES_PASSWORD=bitbucket -e POSTGRES_DB=bitbucket "${POSTGRES_IMAGE:-postgres:16-alpine}" > /dev/null
# Bitbucket reads its licence from the database at start and stays in ERROR if it can't
for _ in $(seq 60); do
  docker exec "$prefix-pg" pg_isready -q -U bitbucket -d bitbucket && break
  sleep 1
done
# FEATURE_WEBSUDO=false lets the seed script call the admin REST API without re-entering the password.
# Search is off: the import doesn't need it, and OpenSearch would need another 1 GB.
docker run -d --name "$prefix-bitbucket" --network "$prefix-net" -p "127.0.0.1:$port:7990" \
  -e JDBC_DRIVER=org.postgresql.Driver -e "JDBC_URL=jdbc:postgresql://$prefix-pg:5432/bitbucket" \
  -e JDBC_USER=bitbucket -e JDBC_PASSWORD=bitbucket \
  -e SEARCH_ENABLED=false -e FEATURE_WEBSUDO=false -e JVM_MINIMUM_MEMORY=512m -e JVM_MAXIMUM_MEMORY=1536m \
  -e SETUP_DISPLAYNAME="gitdepo import test" -e "SETUP_BASEURL=http://127.0.0.1:$port" -e "SETUP_LICENSE=${license//$'\n'/}" \
  -e SETUP_SYSADMIN_USERNAME=admin -e SETUP_SYSADMIN_PASSWORD=admin \
  -e SETUP_SYSADMIN_DISPLAYNAME=Admin -e SETUP_SYSADMIN_EMAILADDRESS=admin@example.com \
  "$image" > /dev/null

for _ in $(seq 120); do
  case "$(curl -s "http://127.0.0.1:$port/status")" in
  '{"state":"RUNNING"}')
    echo "Bitbucket is running on http://127.0.0.1:$port"
    exit 0
    ;;
  '{"state":"ERROR"}') break ;;
  esac
  sleep 5
done
docker logs --tail 100 "$prefix-bitbucket" >&2
echo "Bitbucket did not start" >&2
exit 1
