FROM python:3.12-alpine3.25
RUN apk upgrade --no-cache busybox sqlite-libs
WORKDIR /srv
COPY index.html .
EXPOSE 8080
CMD ["python3", "-m", "http.server", "8080", "--bind", "0.0.0.0"]
