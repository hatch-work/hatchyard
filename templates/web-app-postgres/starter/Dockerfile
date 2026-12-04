# Python on Debian slim. Pin the base by digest before you rely on it
# (docker buildx imagetools inspect python:3.13-slim); every build is
# scanned, and the scan blocks a deploy the policy does not allow.
FROM python:3.13-slim
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY app.py .
USER 10001
EXPOSE 8080
CMD ["python", "app.py"]
