# Unreleased

Changes since the [2.0.0-beta.2 notes](v2.0.0-beta.2.md).

## Fixed

- Show notes are no longer withheld because a public link in them looks
  opaque, contains an ordinary redirect target, or was run together with the
  next word by the publisher. A show or episode title is no longer hidden
  because an address repeats it as readable words.
- A podcast whose episodes or companion files are still being fetched shows
  "In progress" instead of "Degraded", keeps its title while a request is open,
  and lists companions that were not tried yet as pending rather than
  incomplete.
- The podcast heading no longer shows a doubled separator dot.
