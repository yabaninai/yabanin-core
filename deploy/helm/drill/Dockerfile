# The drill uses Patroni with built-in Raft consensus, so no external DCS is required.
FROM postgres:16-alpine@sha256:aa6cb33cf4c19c765cefcf48d96176258800870a9a1e930ad126200f9d825139  # pinned 2026-11-10 (was: postgres:16-alpine)

ARG PATRONI_VERSION=4.1.5
ARG PSYCOPG_VERSION=3.3.6

RUN apk add --no-cache python3 py3-pip \
 && pip install --no-cache-dir --break-system-packages \
      "patroni[raft]==${PATRONI_VERSION}" \
      "psycopg[binary]==${PSYCOPG_VERSION}" \
 && mkdir -p /pgdata /etc/patroni-drill \
 && chown -R postgres:postgres /pgdata /etc/patroni-drill

USER postgres
ENV PGDATA=/pgdata/pg
CMD ["patroni", "/etc/patroni-drill/patroni.yml"]
