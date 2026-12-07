# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

FROM python:3.13-slim@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7

# Pull in Debian security fixes the base image has not picked up yet.
RUN apt-get update \
  && apt-get upgrade -y --no-install-recommends \
  && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY requirements.txt .
# requirements.txt is compiled from requirements.in with every hash:
# pip-compile --generate-hashes --strip-extras requirements.in
# pip is dropped after the install: the service never needs it, and its vendored
# urllib3, msgpack and setuptools copies trail upstream security fixes.
RUN pip install --no-cache-dir --require-hashes -r requirements.txt \
  && pip uninstall --yes pip

COPY main.py .

USER 65534
EXPOSE 8000
ENTRYPOINT ["uvicorn", "main:app", "--host", "0.0.0.0", "--port", "8000"]
