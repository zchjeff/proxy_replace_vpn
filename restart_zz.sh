#!/bin/bash

docker compose -f zz-compose.yml build
docker compose -f zz-compose.yml down
docker compose -f zz-compose.yml up -d
docker compose -f zz-compose.yml logs -f
