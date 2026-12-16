[![Build and Test](https://github.com/wrouesnel/reverse_exporter/actions/workflows/integration.yml/badge.svg)](https://github.com/wrouesnel/reverse_exporter/actions/workflows/integration.yml)
[![Release](https://github.com/wrouesnel/reverse_exporter/actions/workflows/release.yml/badge.svg)](https://github.com/wrouesnel/reverse_exporter/actions/workflows/release.yml)
[![Container Build](https://github.com/wrouesnel/reverse_exporter/actions/workflows/container.yml/badge.svg)](https://github.com/wrouesnel/reverse_exporter/actions/workflows/container.yml)
[![Coverage Status](https://coveralls.io/repos/github/wrouesnel/reverse_exporter/badge.svg?branch=main)](https://coveralls.io/github/wrouesnel/reverse_exporter?branch=main)

# Reverse Prometheus Exporter

Logical-decoding Prometheus Metric Reverse Proxy

# Getting Started

A prebuilt docker container is hosted on Github Packages:

```bash
docker run -it -p 9998:9998 -v $PWD/reverse_exporter.yml:/config/reverse_exporter.yml ghcr.io/wrouesnel/reverse_exporter
```

Or you can build your own:
```bash
docker build -t reverse_exporter .
docker run -p 9998:9998 -v $PWD/myconfig.yml:/config/reverse_exporter.yml reverse_exporter
```

## Purpose

This exporter is designed for appliance-like container environments where multiple Prometheus
exporters should be presented as a single "instance" to a Prometheus server.

The reverse_exporter logically decodes its target exporters on each scrape, allowing them to be 
presented as unique metrics to Prometheus. It appends a new label (enforced to be unique) of `exporter_name`
to each metric so name-colliding metrics from internal exporters can be differentiated (i.e. since most Prometheus
exporters export their own process information as a part of their metrics). If a metric already has an
`exporter_name` (because it came through another reverse_exporter), the names are nested:
exporter `inner` behind an exporter named `outer` becomes `exporter_name="outer/inner"`. Metrics with the same name from
different exporters are merged into one metric family, so the output is valid exposition format.

Each endpoint also reports `reverse_exporter_up{exporter_name="..."}`: 1 if that exporter's scrape
succeeded, 0 if it failed. A failed exporter doesn't fail the endpoint: the other exporters' metrics are
still served, so alert on `reverse_exporter_up == 0`.

tl;dr It's how you get `/metrics` to work with a fat container.

# Notable Functionality

* Combine and merge multiple exporters into a single `/metrics` endpoint
* Append and override metric labels on all reverse proxied metrics
* Per-exporter `reverse_exporter_up` health metric
* Support exposing metrics from static files on disk
* Support intelligent on-scrape dynamic metrics from scripts 
  (multiple scrapes are queued to single script execution preventing overloading)
* Support periodic (cron-like) dynamic metrics from scripts
* Forward query parameters to exporters such as the blackbox_exporter
* TLS support.
* Authentication support via HTTP basic auth and/or TLS client-certificates.

## Quick Start

Run `docker-compose up` in the root of the repository to build and start a
`reverse_exporter` combining the metrics of a Prometheus instance with a
`node_exporter`.

Browse to http://127.0.0.1:9998/metrics to view the results.

## Usage

See [`reverse_exporter.complete.yml`](reverse_exporter.complete.yml) for a config
file including every parameter. Settings under `exporter_defaults` apply to every
exporter of that type unless the exporter sets them itself; by default HTTP
exporters time out after 1s (see [`pkg/config/default_config.yml`](pkg/config/default_config.yml)).

If two exporters on one endpoint produce identical series (for example two
`no_rewrite` exporters exposing the same metric with the same labels), the
endpoint returns HTTP 500 naming the duplicated series rather than serving
samples Prometheus would reject. An exporter whose own output repeats a series
is reported with `reverse_exporter_up` 0 and the rest of the endpoint is served.

When Prometheus sends its scrape timeout (the `X-Prometheus-Scrape-Timeout-Seconds`
header, which it always does), every exporter has to answer within 90% of it;
exporters which don't are reported with `reverse_exporter_up` 0 so the rest of the
scrape still arrives in time.

The container image is built `FROM scratch` and runs as `nobody` (65534). It has no
shell, so `exec` and `exec_cached` scripts need an image of your own built on top
of one with the interpreters they use. Run it with `--user 0` if it has to read
files, or create sockets, that only root can.

Output from exporters is unbounded by default. Set `max_response_bytes` on an
exporter, or for every exporter of a type under `exporter_defaults`, to cap how much
of its HTTP body, file or script output is read per scrape: an exporter over the
limit is reported with `reverse_exporter_up` 0. Merging uses roughly 40 times the
size of the metrics text in memory.

# Hacking

To get started with the repository run `go run mage.go autogen` to configure
your repositories build hooks.

To build a binary for your current platform run `go run mage.go binary`
