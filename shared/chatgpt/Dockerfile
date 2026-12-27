# Build from an operator-trusted QwenPaw or DeepSeek Harness Worker image.
ARG WORKER_IMAGE
FROM ${WORKER_IMAGE}
USER root
ARG PIP_INDEX_URL=https://pypi.org/simple
RUN python3 -m venv /opt/at/venv && /opt/at/venv/bin/pip install --no-cache-dir 'httpx==0.28.1' 'PyJWT[crypto]>=2.10.1,<3' \
 && useradd -m -u 10302 -U member && chmod 711 /root \
 && mkdir -p /root/agentteams-fs/agents /var/log/agentteams && chown 10302:10302 /var/log/agentteams /root/agentteams-fs /root/agentteams-fs/agents
RUN if [ -d /opt/agentteams/dsh-template ]; then chmod -R a+rX /opt/agentteams/dsh-template; fi
COPY shared/lib/chatgpt_session.py /opt/at/venv/lib/python3.11/site-packages/chatgpt_session.py
COPY shared/chatgpt/account.py /opt/at/account.py
ENTRYPOINT ["/opt/at/venv/bin/python","-I","/opt/at/account.py","serve"]
