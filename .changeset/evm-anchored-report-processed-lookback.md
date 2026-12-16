---
"evm": patch
---

#bugfix WriteReport ReportProcessed log lookups use a start block fixed once per request instead of a window that slides with latest. With the new `minBlockTime` config it is anchored to the execution timestamp (capped at 240s), otherwise to `forwarderLookbackBlocks`.
