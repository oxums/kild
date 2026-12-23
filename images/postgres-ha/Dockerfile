# The members of a high-availability group (core/pgha, D360): the official
# Postgres image with Patroni in it. Without a group's configuration it is the
# official image. Extensions: build it on an image that has them, Debian based:
#   docker build --build-arg BASE=<your image> -t <registry>/postgres-ha:18 images/postgres-ha
ARG MAJOR=18
ARG BASE=postgres:${MAJOR}-trixie
FROM ${BASE}
USER root

# Patroni as the PostgreSQL project packages it, by checksum. Older packages move to the archive.
ARG PATRONI_DEB=patroni_5.0.0-1.pgdg13+1_all.deb
ARG PATRONI_SHA256=51ce932bec696bfe985910fa2698a8bba58091d0ce611091492198f817586ce8
RUN set -eu; \
    command -v apt-get >/dev/null || { echo "This base has no apt. Members need a Debian based image: C libraries that sort text differently would break indexes." >&2; exit 1; }; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl; \
    for u in https://apt.postgresql.org https://apt-archive.postgresql.org; do \
        ! curl -fsSL --retry 3 -o /tmp/patroni.deb "$u/pub/repos/apt/pool/main/p/patroni/$PATRONI_DEB" || break; \
    done; \
    echo "$PATRONI_SHA256  /tmp/patroni.deb" | sha256sum -c -; \
    apt-get install -y --no-install-recommends /tmp/patroni.deb python3-etcd; \
    apt-get purge -y --auto-remove curl; \
    rm -rf /tmp/patroni.deb /var/lib/apt/lists/*; \
    patroni --version

COPY kild-ha-entrypoint kild-ha-health /usr/local/bin/
RUN chmod 0755 /usr/local/bin/kild-ha-entrypoint /usr/local/bin/kild-ha-health
ENTRYPOINT ["kild-ha-entrypoint"]
CMD ["postgres"]
