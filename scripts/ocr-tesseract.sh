#!/bin/sh
# Reads the text inside one image on this machine and prints only that text.
#
# Use it with:  wa-mcp serve --describe-image-cmd /path/to/ocr-tesseract.sh
#
# Needs tesseract (Debian/Ubuntu: apt install tesseract-ocr plus the
# tesseract-ocr-<lang> packages you want; macOS: brew install tesseract
# tesseract-lang). Nothing leaves the machine.
#
# This is OCR, not a description: a photo with no text in it gives an
# empty result, stored as "(nothing recognized)". That is on purpose. OCR
# copies what is written and cannot be talked into anything by it.
#
# Settings (environment variables):
#   WA_OCR_LANGS  tesseract languages, joined with + (default: eng)
#   WA_OCR_BIN    path to tesseract
set -eu

file=${1:?usage: ocr-tesseract.sh <image file>}
bin=${WA_OCR_BIN:-tesseract}

"$bin" "$file" stdout -l "${WA_OCR_LANGS:-eng}" 2>/dev/null
