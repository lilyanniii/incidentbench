FROM python:3.12-slim

ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
WORKDIR /srv

# Install dependencies first so code-only changes reuse the cached layer.
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

COPY app/ ./app/

RUN useradd --uid 10001 --no-create-home appuser
USER 10001

EXPOSE 8000
# One worker on purpose: prometheus_client keeps metrics in process memory,
# so several workers would each report partial counts.
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8000"]
