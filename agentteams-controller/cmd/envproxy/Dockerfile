# Optional standalone image. Supply a Linux agentteams-envproxy binary in
# the build context. Reuse an Ubuntu tools image with iptables and setpriv.
ARG TOOLS_IMAGE=ubuntu:24.04
FROM ${TOOLS_IMAGE} AS tools
RUN if ! (command -v iptables && command -v ip6tables && command -v setpriv && test -s /etc/ssl/certs/ca-certificates.crt); then \
        apt-get update && apt-get install --no-install-recommends -y iptables util-linux ca-certificates; \
    fi
RUN set -eu; mkdir -p /out/run /out/etc /out/usr/local/bin; \
    files="/usr/sbin/iptables /usr/sbin/ip6tables /usr/bin/setpriv"; \
    cp -L --parents $files /etc/ssl/certs/ca-certificates.crt /out; \
    for mod in owner REDIRECT tcp; do cp -L --parents /usr/lib/*/xtables/lib*_$mod.so /out; done; \
    ldd $files /usr/lib/*/xtables/libxt_owner.so | awk '$2 == "=>" && $3 ~ /^\// {print $3} $1 ~ /^\// && $1 !~ /:$/ {print $1}' \
      | sort -u | xargs -r cp -L --parents -t /out
FROM scratch
COPY --from=tools /out/ /
COPY agentteams-envproxy /usr/local/bin/agentteams-envproxy
ENV PATH=/usr/local/bin:/usr/sbin:/usr/bin
ENTRYPOINT ["/usr/local/bin/agentteams-envproxy","init"]
