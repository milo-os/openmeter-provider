#!/bin/bash
# Prints midnight UTC today: when the suite's contract starts. The staff
# portal starts one at midnight UTC on the day picked; one entered days
# after it started is ../contract-late's.
set -euo pipefail
date -u +%Y-%m-%dT00:00:00Z
