#!/usr/bin/env bash

# Prints more leading spaces than the default max_output_length of 80.
printf '%100s%s\n' '' 'DiskHung: /dev/sda1 unresponsive'
exit 1
