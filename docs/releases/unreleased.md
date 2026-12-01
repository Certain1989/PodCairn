# Unreleased — original-first archiving

- Preserve structurally qualified publisher audio and embedded metadata unchanged, including MP3. Keep historical normalization only for exact reconstruction of an older baseline.
- Add PCM/float/G.711/ADPCM WAV, indexed MP4 publisher metadata, AIFF/AIFC and CAF, ADTS AAC, supported fragmented audio MP4 and chained/multichannel Ogg variants, ordinary picture metadata and chapter notes.
- Add MPEG Layer I/II, AU, Ogg FLAC, self-contained lossless/hybrid WavPack and audio-only Matroska/WebM, including laced blocks and additional Matroska AAC/FLAC/PCM variants; qualify real HE-AAC and HE-AAC v2 with an independent test encoder.
- Retain structurally qualified originals with bounded opaque metadata and show the initial qualification reason; keep them once in the masked private archive; retain ownership, hashes, verification, repair and deletion.
- Automatically requalify and journal promotion of eligible protected originals, including local recovery while paused or retired; preserve unknown-history restrictions.
- Acquire publisher-declared chapters, chapter artwork, episode/show artwork, transcripts and notes independently; expose qualified local asset references through authenticated RSS and report incomplete material.
- Retain companion documents up to 10 MiB with no lifetime identity quota; support sanitized GIF artwork derivatives and separate RSS working-set limits.
- Continue same-source companion retries after episode withdrawal; support qualified JSON transcripts, HTML-to-text notes and unique alternate-enclosure fallback before publication.
- Preserve inline Podlove Simple Chapters and their explicit artwork, and present bounded HTML transcripts as qualified plain text. Retain recognizable external chapter originals and their declared pictures even if the timeline is unusable, and preserve mixed XML publisher notes. Independently qualify chapter-local pictures in ID3v2.3 and v2.4.
- Add single-channel AMR/AMR-WB and Ogg Speex framing support, verified with independent speech encoders; preserve audio-only 3GP/3G2 AAC and ordinary and fragmented AMR/AMR-WB samples, including unfamiliar bounded compatibility brand codes when the audio structure is qualified.
- Recover interrupted artwork publication, reconcile inactive archive namespaces, reuse bounded RSS verification evidence with deterministic working-set eviction, and return retry hints when RSS admission is busy.

This draft is not release acceptance. Unrecognized or structurally unqualified variants remain held; protected originals remain private unless current qualification establishes safe exposure. Actual client interoperability and deployment filesystem qualification remain separate checks.
