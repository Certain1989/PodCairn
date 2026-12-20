# Unreleased

Changes since the [2.0.0-beta.1 notes](v2.0.0-beta.1.md), from the first real
beta installation. Catalogue schema 31 and local settings format 3 are
unchanged; archives created with 2.0.0-beta.1 remain usable in place.

- Podcast and episode titles are kept when a show-note link query contains
  `;`; such feeds previously fell back to generic names and the folder
  `podcast`. Existing folder names are not renamed.
- Common publisher ID3 forms qualify (comment and lyrics language codes in any
  case or left unspecified, Exif sub-IFD technical tags), and refusals name
  the specific tag reason.
- Publisher material in a structurally valid original (tag frames in every
  supported tag system, artwork and its embedded metadata) is delivered unless
  it contains a known private value of the feed; credential-bearing or active
  links and linked ID3 pictures stay refused, and **Conservative metadata
  redaction** keeps the strict allow-list. Previously protected originals that
  now qualify are published by local reconciliation without changing bytes or
  paths. See [storage](../guides/storage.md).
- Direct RSS Add offers **Preview public feed** with the same preview as
  directory results (title, author, description, item count, dates, recent
  items, artwork indication).
- Management pages wait up to five seconds for the catalogue while archive
  work writes, then show a themed temporarily unavailable page; views changed
  while being read show a themed notice instead of plain-text errors.
- Byte-size settings are shown and entered in readable units with an exact
  byte count; environment, command-line and stored values stay exact.
