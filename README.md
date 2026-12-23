# RigPool

RigPool verbindet normale PCs im selben LAN, damit ein großes Sprachmodell
läuft, das auf keinen der PCs allein passt. Gerechnet wird mit
[llama.cpp](https://github.com/ggml-org/llama.cpp), unverändert bis auf ein
Zusatzpaket, das nur für [Vorausraten](#vorausraten) und
[Kompression](#kompression-zwischen-den-pcs) nötig ist. RigPool kümmert sich um die sichere Verbindung, die Speicherprüfung und um Ausfälle.

**Mehr Speicher, nicht mehr Tempo.** Die PCs rechnen bei jedem Token
nacheinander. Vorausraten kann diesen Verlust verkleinern. Passt ein Modell schon auf einen PC, ist es dort allein fast
immer schneller.

## Stand

Version 1 in Entwicklung: **2 PCs, ein Modell, Verbindung von Hand, Chat im Browser und über die API.**
Windows und Linux, 64 Bit.

Getestet ist bisher mit kleinen Modellen auf der CPU und beiden Rollen auf
einem Rechner. Ein Test mit echten Grafikkarten und zwei PCs im LAN steht noch aus.

Geplant, aber noch nicht enthalten: automatische Suche, Kopplung per kurzem
Code, 5 PCs, Neuverteilen nach einem Ausfall.

## Einrichten

**Hauptrechner** ist am besten der PC mit der stärksten Grafikkarte. Nur dort
liegt das Modell. Der andere PC ist der **Worker**.

### 1. Auf beiden PCs

1. RigPool bauen (Go 1.26 oder neuer): `go build ./cmd/rigpool`
2. llama.cpp **v1.2.0, Build b13368** von der
   [Release-Seite](https://github.com/ggml-org/llama.cpp/releases/tag/b13368)
   laden und entpacken. Auf beiden PCs derselbe Build, die Variante darf sich
   unterscheiden (CUDA für NVIDIA, Vulkan für AMD und Intel, CPU ohne
   Grafikkarte). Für CUDA zusätzlich das passende `cudart`-Archiv in denselben
   Ordner entpacken.
3. Geräte-ID anzeigen und notieren:

```bash
rigpool id
```

### 2. Auf dem Worker

```bash
rigpool join --main-id ID-DES-HAUPTRECHNERS --llama-dir ORDNER-MIT-LLAMA.CPP --save
```

Fragt die Windows-Firewall nach, nur **private Netzwerke** erlauben. Unter Linux
mit aktiver Firewall TCP-Port 7420 für das eigene LAN freigeben. Für
`ggml-rpc-server` nie eine Freigabe anlegen. **Port 7420 nicht im Router weiterleiten.**

### 3. Auf dem Hauptrechner

```bash
rigpool start --worker 192.168.1.20 --worker-id ID-DES-WORKERS --model modell.gguf --llama-dir ORDNER-MIT-LLAMA.CPP --save
```

RigPool prüft Verbindung, llama.cpp-Version und Speicher, lädt das Modell und
meldet „Bereit“. Beim ersten Mal geht der Anteil des Workers durchs Netz: 10 GB
brauchen über Gigabit-LAN etwa anderthalb Minuten, über WLAN deutlich länger.
Mit `--cache` auf dem Worker geht es beim nächsten Mal schneller.

Dank `--save` reichen danach `rigpool join` und `rigpool start`.

### 4. Chatten

**Im Browser:** auf dem Hauptrechner `http://127.0.0.1:8080/` öffnen. Die Adresse
steht auch in der Ausgabe von `rigpool start`. Während das Modell arbeitet, zeigt
die Seite nur, was gerade passiert. Die Antwort erscheint, wenn sie fertig ist.
Neu laden oder schließen bricht nichts ab. Die Chats liegen nur im Speicher und
sind nach einem Neustart von RigPool weg.

**Mit anderen Programmen:** Jedes Programm mit OpenAI-kompatibler API
funktioniert, Basis-URL `http://127.0.0.1:8080/v1`. Zum Ausprobieren:

```bash
curl http://127.0.0.1:8080/v1/chat/completions -H "Content-Type: application/json" -d '{"messages":[{"role":"user","content":"Hallo!"}]}'
```

**Von anderen Geräten im LAN:** `rigpool start` mit
`--api 0.0.0.0:8080 --api-key EIN-LANGER-SCHLÜSSEL` starten und
`http://IP-DES-HAUPTRECHNERS:8080/` öffnen. Die Seite fragt nach dem Schlüssel.
Diese Verbindung ist nicht verschlüsselt.

## Vorausraten

Ohne Vorausraten rechnet immer nur ein PC, der andere wartet. Mit einem kleinen
**Draft-Modell** rät RigPool die nächsten Token und schickt sie sofort los.
Beide PCs rechnen dann gleichzeitig. Jedes Token entscheidet das große Modell.
Falsch geratene werden verworfen und auf allen PCs zurückgerollt.

1. Zusatzpaket `rigpool-llama-b13368` für Windows oder Linux laden: unter
   [Actions](https://github.com/GotUrBack-Public/RigPool/actions/workflows/ci.yml)
   den neuesten grünen Lauf auf `main` öffnen, unten bei „Artifacts“ (dafür muss
   man bei GitHub angemeldet sein). Oder [selbst bauen](llama.cpp/README.md).
2. Auf dem **Hauptrechner** den llama.cpp-Ordner kopieren und die Dateien aus dem
   Zusatzpaket in die Kopie legen, vorhandene ersetzen. Unter Linux danach
   `chmod +x llama-server`. Der Worker bleibt, wie er ist.
3. Ein kleines Modell **aus derselben Familie** nehmen, zum Beispiel ein 0,5B-
   zu einem 32B-Modell. RigPool prüft vor dem Start, ob der Tokenizer passt.

```bash
rigpool start --llama-dir KOPIERTER-ORDNER --draft kleines-modell.gguf --save
```

Abschalten mit `--speculate=false`. Gut zu wissen:

- Es beginnt mit 4 geratenen Token. Bei vielen Treffern werden es mehr, bei
  wenigen weniger, zuletzt macht es eine Pause.
- Das große Modell muss ganz auf die Geräte des Pools passen, auch der
  Hauptrechner rechnet mit. Geht es nicht, nennt RigPool den Grund und läuft
  ohne Vorausraten.
- Es wirkt nur, solange eine einzige Anfrage läuft.
- Die Antworten kommen immer vom großen Modell. Bei Token, die fast gleich
  wahrscheinlich sind, kann der Text trotzdem anders ausfallen, weil llama.cpp
  mehrere Token auf einmal anders rundet als einzeln.
- Ob es schneller wird, hängt von Modell, Text und PCs ab. Gemessen ist das auf
  echten PCs noch nicht. Raten, Hauptrechner und Worker brauchen eigene
  Rechenleistung: Teilen sie sich einen Prozessor, wird es langsamer.

## Kompression zwischen den PCs

An der Grenze zwischen zwei PCs wandern Zwischenergebnisse durchs Netz. Mit dem
Zusatzpaket (siehe [Vorausraten](#vorausraten), nur auf dem Hauptrechner)
verkleinert RigPool sie nach einer festen Regel. Die langsamere Verbindung der
beiden PCs entscheidet:

| Verbindung | Format | Größe |
|---|---|---|
| ab 10 Gbit/s | unverändert | 100 % |
| 1 bis unter 10 Gbit/s, oder unbekannt | float16 | 50 % |
| WLAN, oder unter 1 Gbit/s | int8 mit einer Skalierung je 32 Werte | 27 % |

Selbst festlegen mit `--compress off`, `float16` oder `int8`, zurück zur Regel
mit `--compress auto`. Umgerechnet wird auf der Grafikkarte, bevor die Daten in
den RAM kopiert werden. Was gerade gilt und warum, steht in `/rigpool/status`.

- float16 ändert die berechneten Wahrscheinlichkeiten kaum, int8 etwas mehr. Bei
  längeren Antworten kann der Text trotzdem anders weitergehen, sobald zwei
  Token fast gleich wahrscheinlich sind. Wer das nicht möchte, nimmt
  `--compress off`.
- Nicht jedes Modell lässt es an jeder Stelle zu, zum Beispiel wenn ein Teil der
  letzten Schicht des Workers woanders liegt. Dort bleibt es unkomprimiert, und
  der Status sagt es.
- Spürbar ist der Gewinn vor allem beim Einlesen langer Prompts. Beim Schreiben
  der Antwort zählt eher die Verzögerung des Netzes.
- Komprimiert werden nur die Zwischenergebnisse, nicht die Bewertung aller
  möglichen Token am Schluss. Rechnet der Worker die letzte Schicht, kommt sie je
  Token unverändert zurück. Bei großem Wortschatz ist das ein halbes MiB.
- Virtuelle Netzwerkkarten (Hyper-V, VPN) und WLAN-Brücken melden oft eine
  falsche Geschwindigkeit. Dann das Format selbst festlegen.

## Wenn etwas ausfällt

- `http://127.0.0.1:8080/health` und `/rigpool/status` zeigen, was los ist.
- Fällt der Worker aus, bekommen laufende und neue Anfragen nach spätestens
  etwa 10 Sekunden eine Meldung mit dem Grund. Kommt er zurück, lädt RigPool
  das Modell von selbst neu.
- **Grenze:** Hängt auf dem Worker nur `ggml-rpc-server` fest, etwa wegen eines
  Grafiktreibers, während RigPool dort weiterläuft, gibt es keine Meldung. Dann
  auf dem Worker `rigpool join` neu starten.
- `rigpool start -v` und `rigpool join -v` zeigen die Ausgaben von llama.cpp.

## Speicher

- Der Worker stellt normalerweise seine Grafikkarte bereit, ohne Grafikkarte
  seinen RAM. Beides zusammen: `rigpool join --device CUDA0,CPU`.
- Was in keine Grafikkarte passt, landet im RAM des Hauptrechners und bremst.
- Eine im Prozessor eingebaute Grafikkarte teilt sich den RAM mit dem PC.
  RigPool prüft beides einzeln und kann diesen Speicher doppelt zählen.
- `--ctx` (Standard 8192) braucht ebenfalls Speicher. Passt ein Modell knapp
  nicht, hilft oft ein kleinerer Wert.

## Sicherheit

Der RPC-Teil von llama.cpp hat keinen eigenen Schutz und eine öffentlich
bekannte, noch offene Lücke (CVE-2026-155920). RigPool lässt ihn deshalb nur auf
`127.0.0.1` laufen. Zwischen den PCs läuft alles durch TLS 1.3, und beide Seiten
prüfen die Geräte-ID der anderen.

Kopplung heißt volles Vertrauen: Wer einen der gekoppelten PCs kontrolliert,
kann den anderen angreifen und Chats mitlesen. Nur eigene PCs koppeln.
Einzelheiten stehen im [Design](docs/design-v1.md) und im
[Design der Web-Oberfläche](docs/web-ui.md).

## Entwickeln

```bash
go test ./...
```

Unter Linux prüft das mit installiertem Chrome oder Chromium auch die Seite im Browser.

Mit echtem llama.cpp:

```bash
RIGPOOL_E2E_LLAMA_DIR=/pfad/zu/llama.cpp RIGPOOL_E2E_MODEL=/pfad/zu/modell.gguf go test -v -run RealLlama ./internal/host
```

Vorausraten, mit dem Zusatzpaket:

```bash
RIGPOOL_E2E_PATCHED_DIR=/pfad/zu/llama.cpp RIGPOOL_E2E_TARGET=/pfad/zu/gross.gguf RIGPOOL_E2E_DRAFT=/pfad/zu/klein.gguf go test -v -run RealSpeculation ./internal/host
```

## Lizenz

Siehe [LICENSE](LICENSE).
