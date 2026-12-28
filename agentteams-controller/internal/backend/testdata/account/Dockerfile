FROM python:3.13-slim-bookworm
RUN mkdir -p /opt/venv/bin && ln -s /usr/local/bin/python /opt/venv/bin/python
COPY account.py /opt/at/account.py
CMD ["sleep", "3600"]
