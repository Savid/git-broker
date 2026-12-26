#!/bin/sh
# Removes everything demo/up.sh made.
docker rm -f demo-agent demo-host demo-broker demo-github >/dev/null 2>&1
docker network rm demo-front demo-back >/dev/null 2>&1
docker volume rm demo-data >/dev/null 2>&1
true
