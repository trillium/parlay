# Server-owned ender matching vs the herdr page's local matcher

```mermaid
flowchart LR
  subgraph before
    A1["'out,send it' / 'send-it' / 'send it ...'"] --> B1[engine: no match]
    B1 --> C1[no submit while SSE healthy]
    A1 --> D1[page fallback matches, only when stream is down]
  end
  subgraph after
    A2["same dictation"] --> B2[engine matches: armTimer submit]
    B2 --> C2[1s hold -> submitNow on SSE]
  end
```

Test: `TestEnderDictationVariants` (failed on 5 inputs before, passes after);
`bin/parlay-voice-roundtrip.test.sh` 8/8 (new step 3b).
