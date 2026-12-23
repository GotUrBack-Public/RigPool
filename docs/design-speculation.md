# Vorausraten: Design

Stand: 2026-12-23. Gilt für llama.cpp v1.2.0 (Build b13368).

## Problem

Das Modell ist nach Schichten verteilt. Ein Token läuft nacheinander durch alle
PCs, und das nächste kann erst beginnen, wenn das vorige feststeht. Bei n PCs
stehen also immer n-1 still.

## Lösung

Ein kleines Draft-Modell auf dem Hauptrechner rät weiter, während das große noch
rechnet. Jeder Schub geratener Token geht sofort in die Pipeline.

```
Zeit ─────────────────────────────────────────▶
Draft    rät B   rät C   rät D   rät E'
Worker   A       B       C       D       E
Haupt            A       B       C       D       …
prüft                    A→B ✓   B→C ✓   C→X ✗   D, E verwerfen, weiter mit X
```

Das folgt der Idee von PipeInfer (arXiv 2407.11798), SpecPipe (2504.04104) und
FlowSpec (2507.02620). Übernommen ist der gemeinsame Kern: fortlaufend raten,
asynchron rechnen, früh abbrechen. Nicht übernommen sind die Ratebäume von
SpecPipe und FlowSpec, weil llama.cpp dafür mehrere KV-Sequenzen je Anfrage und
eine eigene Verteilung bräuchte.

## Was mit llama.cpp-RPC nicht geht

| Wunsch | Unverändertes llama.cpp | Lösung |
|---|---|---|
| Geratenes sofort einreihen | wartet nach jedem Schub | Änderung am `llama-server` |
| PCs reichen Ergebnisse nebenher weiter | der Hauptrechner blockiert beim Umkopieren | Änderung am RPC-Client |
| Falsche Berechnungen abbrechen | nicht vorgesehen | wartende Befehle werden verworfen |
| **Laufende** Berechnung abbrechen | nicht möglich, das Protokoll kennt es nicht | läuft zu Ende, das Ergebnis wird überschrieben |

Die Änderung ist die kleinste, die alles Nötige abdeckt: nur der Hauptrechner
braucht das [Zusatzpaket](../llama.cpp/README.md), Protokoll und Worker bleiben gleich.

## Ablauf

1. Vor dem Start: gleicher Tokenizer? Zusatzpaket vorhanden? Passt das
   Draft-Modell zusätzlich in den Speicher?
2. Der Hauptrechner startet einen eigenen `ggml-rpc-server` auf `127.0.0.1`. Er
   ist die letzte Station und prüft. So hat jede Station eine eigene
   Warteschlange, auch wenn der Hauptrechner auf der CPU rechnet.
3. Unterwegs sind höchstens so viele Schübe wie Stationen plus einer. llama.cpp
   erlaubt vier Stationen gleichzeitig, bei 5 PCs also fünf Schübe.
4. Passt das nächste Token zum geratenen, geht es weiter. Sonst: Wartendes
   verwerfen, KV-Cache auf allen PCs zurückrollen, mit dem richtigen Token neu beginnen.
5. Alle 8 geprüften Token wird die Länge angepasst: ab 80 % Treffern plus 2,
   unter 50 % halbiert, bei Länge 1 und zu wenigen Treffern 64 Token Pause.

Draft-Modell und eigener Modellanteil rechnen gleichzeitig. Rechnen beide auf
der CPU, teilt RigPool die Kerne fest auf. Ohne Aufteilung war es im Test
sechsmal langsamer, weil die Threads von llama.cpp aktiv aufeinander warten.

## Richtigkeit

- Das große Modell zieht jedes Token selbst, mit derselben Zufallsfolge wie ohne
  Vorausraten. Das Draft-Modell bestimmt nur, was vorab berechnet wird.
- Der Test `TestRealSpeculation` vergleicht die Antworten mit und ohne
  Vorausraten Zeichen für Zeichen, mit und ohne Zufall, bei richtigen und
  falschen Treffern und nach einem Verbindungsabriss.
- Verglichen wird mit einem geratenen Token je Schub. Bei größeren Schüben
  rundet llama.cpp in den letzten Stellen anders, auch ohne diese Änderung. Aus
  demselben Grund rechnen beide Seiten im Test mit gleich vielen Threads.

## Nicht geprüft

Echte Grafikkarten, zwei echte PCs, mehr als drei Stationen und ob es dort
schneller wird.
