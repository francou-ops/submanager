FROM python:3.12-slim

RUN apt-get update && \
    apt-get install -y --no-install-recommends ffmpeg util-linux && \
    rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY requirements.txt /app/requirements.txt
RUN pip install --no-cache-dir -r /app/requirements.txt

COPY app /app/app

ENV DATA_DIR=/app/data \
    MEDIA_ROOT=/data \
    TARGET_LANG=es-MX \
    PYTHONUNBUFFERED=1

EXPOSE 9877

HEALTHCHECK --interval=60s --timeout=5s --retries=3 --start-period=15s \
  CMD python -c "from urllib.request import urlopen; urlopen('http://127.0.0.1:9877/health', timeout=3).close()"

CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "9877"]
