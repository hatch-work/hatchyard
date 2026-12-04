# Python on Debian slim, pinned by digest (resolved 2026-12-04). To move
# to a newer build, look up the new digest of python:3.13-slim; every build is
# scanned, and the scan blocks a deploy the policy does not allow.
FROM python:3.13-slim@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY app.py .
USER 10001
EXPOSE 8080
CMD ["python", "app.py"]
