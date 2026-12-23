# Zusatzpaket für Vorausraten und Kompression

`rigpool.patch` ändert llama.cpp **b13368** (Commit `7b923e6`), damit alle PCs
gleichzeitig rechnen können und weniger Daten zwischen ihnen fließen. Gebraucht
wird es **nur auf dem Hauptrechner**. Worker laufen weiter mit dem offiziellen
llama.cpp. Wie beides funktioniert: [Vorausraten](../docs/design-speculation.md),
[Kompression](../docs/design-compression.md).

## Warum eine Änderung nötig ist

llama.cpp kennt spekulatives Dekodieren, wartet aber nach jedem Schub geratener
Token auf das Ergebnis. Über RPC kommt dazu, dass der Hauptrechner beim
Weiterreichen der Zwischenergebnisse blockiert und Verworfenes nicht
zurückziehen kann. Mit Einstellungen allein lässt sich das nicht lösen.

Aktivierungen verschickt llama.cpp immer als float32. Eine Einstellung für ein
kleineres Format gibt es nicht.

| Datei | Änderung |
|---|---|
| `ggml/src/ggml-rpc/ggml-rpc.cpp` | Zwischenergebnisse gehen im Hintergrund von PC zu PC. Noch nicht abgeschickte Befehle lassen sich verwerfen. Das Protokoll bleibt gleich. |
| `src/llama-context.*`, `src/llama-ext.h` | Mehrere Berechnungen gleichzeitig unterwegs, jede mit eigenem Platz für ihr Ergebnis. |
| `tools/server/server-context.cpp` | Raten, einreihen, prüfen, zurückrollen und die Zahl der geratenen Token anpassen. |
| `src/llama-graph.*`, `src/llama-cparams.h` | Umrechnen in float16 oder int8 an der Grenze zwischen zwei Geräten, nur mit `LLAMA_RPC_COMPRESS`. |
| `common/*` | Der Schalter `--spec-draft-pipeline` für das Vorausraten. |

## Selbst bauen

Die CI baut das Paket für Windows und Linux mit den Einstellungen der
offiziellen Pakete, siehe [ci.yml](../.github/workflows/ci.yml), Job `addon`.
Von Hand, im Quelltext von b13368:

```bash
git apply --whitespace=nowarn /pfad/zu/RigPool/llama.cpp/rigpool.patch
```

```bash
cmake -B build -G Ninja -DCMAKE_BUILD_TYPE=Release -DGGML_BACKEND_DL=ON -DGGML_NATIVE=OFF -DGGML_CPU=OFF -DGGML_RPC=ON -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_EXAMPLES=OFF -DLLAMA_BUILD_NUMBER=13368 -DLLAMA_BUILD_COMMIT=7b923e6 -DCMAKE_INSTALL_RPATH='$ORIGIN' -DCMAKE_BUILD_WITH_INSTALL_RPATH=ON && cmake --build build --target llama-server ggml-rpc
```

```bash
bash /pfad/zu/RigPool/llama.cpp/pack.sh build/bin LICENSE zusatzpaket
```
