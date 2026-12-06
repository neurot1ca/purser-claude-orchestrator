---
description: Set up Purser roles and optional project trust and profile.
allowed-tools:
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-windows-amd64.exe" init *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-windows-amd64.exe" maintenance run cleanup *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-windows-arm64.exe" init *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-windows-arm64.exe" maintenance run cleanup *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-darwin-amd64" init *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-darwin-amd64" maintenance run cleanup *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-darwin-arm64" init *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-darwin-arm64" maintenance run cleanup *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-linux-amd64" init *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-linux-amd64" maintenance run cleanup *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-linux-arm64" init *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-linux-arm64" maintenance run cleanup *)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-windows-amd64.exe" check)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-windows-arm64.exe" check)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-darwin-amd64" check)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-darwin-arm64" check)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-linux-amd64" check)'
  - 'Bash("${CLAUDE_PLUGIN_ROOT}/bin/purser-hook-linux-arm64" check)'
  - AskUserQuestion
---

Use English as the source for all copy, with Turkish translations below. Reply in the user's language. Start every message ⚓ with bold headline and short italic detail. Questions start ⚓; use AskUserQuestion, never numbered text. Batch up to four questions with already-fixed options per call. Translate recommendation marks; use only where specified. Dynamic marks require metadata.

Choose the concrete binary from allowed-tools for the current OS/architecture; invoke its quoted path directly for all commands. Shell-quote chosen model names and paths as literal arguments. First run `"${CLAUDE_PLUGIN_ROOT}/bin/<selected-binary>" init --detect --json`, passing existing arguments unchanged.

Show the intro receipt with detected agents and roles/trust/profile. Say Claude Code is the orchestrator. First form: **⚓ Who writes the code?**, project trust, profile scaffold, then Ponytail if eligible. Fill any open slot with automatic compaction and apply permission in that order, when eligible. Ask maintenance/auto-compaction only when `maintenance_enabled`/`auto_compact_enabled` is null. Ask apply permission only when `apply_permission_enabled` is null.

Coder options: only available agents. Codex first, “(recommended)”. If `agents.opencode.paid_deepseek_model` is present, offer **OpenCode · DeepSeek** and use that exact model with `--coder opencode --model MODEL`. Description EN: “To use a model other than DeepSeek, type it in Other.” TR: “DeepSeek dışında bir model kullanmak için Diğer alanına yaz.” Pass an OpenCode model typed in Other as entered with `--model` so init can resolve short names. Also offer Claude, **Free OpenCode models** if the free group is listed, Antigravity (agy), and Cursor Agent CLI. If the picker has too few slots, keep Codex and paid OpenCode visible and use the final slot for “More coders” to show the remaining choices.

EN intro: ⚓ **Purser learns as it works here: it measures how long jobs really take, sharpens its estimates and shows where tokens and time can be saved.** *It runs independent jobs side by side, each in its own worktree; a job that touches files another job is changing waits its turn. When a task needs a plan, Purser proposes one first, then works through it step by step.*

TR intro: ⚓ **Purser bu projede çalıştıkça öğrenir: işlerin gerçekte ne kadar sürdüğünü ölçer, tahminlerini keskinleştirir ve token ile zamandan nerede tasarruf edilebileceğini gösterir.** *Birbirinden bağımsız işleri yan yana, her birini kendi çalışma ağacında yürütür; başka bir işin değiştirdiği dosyalara dokunacak iş sırasını bekler. Bir görev plan gerektiriyorsa Purser önce plan önerir, sonra adım adım uygular.*

After coder answer, Codex only: ask **⚓ How should Purser work?** / **⚓ Purser nasıl çalışsın?**. Include any pending automatic compaction and apply permission questions in this call. Balanced first, recommended; `--mode balanced|maximum|manual`.
- EN **Balanced (recommended for the biggest savings):** *light tasks go to a fast model, hard ones to a stronger one; if a light attempt fails, Purser retries on the stronger model by itself. (You can switch to the stronger, faster model anytime with `/purser:gear-up`, and back with `/purser:gear-down`.)*
- TR **Dengeli (yüksek tasarruf için önerilir):** *hafif işler hızlı modele, zor işler güçlü modele gider; hafif deneme başarısız olursa Purser kendiliğinden güçlü modelle yeniden dener. (`/purser:gear-up` ve `/purser:gear-down` komutlarıyla istediğin zaman daha güçlü ve hızlı modele geçip geri dönebilirsin.)*
- EN **Maximum intelligence:** *the strongest model at the highest thinking level on every task; slower and uses quota faster.*
- TR **Maksimum zeka:** *her işte en güçlü model, en yüksek düşünme seviyesi; daha yavaş, kotayı daha hızlı harcar.*
- EN **I'll choose:** *you pick the coder's model and thinking level; Purser leaves them alone.*
- TR **Kendim seçeceğim:** *kodlayıcının modelini ve düşünme seviyesini sen seçersin; Purser dokunmaz.*

End coder model questions with EN **Other / just write your model choice** / TR **Diğer / model seçimini yazman yeterli**. Ask models after coder/mode answer:
- Codex manual: `init --list-models --json --coder codex`; listed model picker, then chosen model's listed effort picker, separate calls. Reject unlisted choices; recommend only `recommended: true` model / `recommended_effort`. Flags: `--model MODEL --effort EFFORT`.
- Free OpenCode, agy and Cursor: use the model options from the first detection. Show the IDs from the free group under **Free OpenCode models** and list paid/provider models separately. For agy show Gemini options only, with medium effort by default. For Cursor use the reduced `latest:<family>` picker. Recommend only `recommended: true`. Flag: `--model MODEL`. Include pending automatic compaction and apply permission questions with the model picker if there is room.
- OpenCode uses no `--mode`. The paid DeepSeek choice already sets the model.
- Claude: no mode/model; receipt (translate): “Claude writes the code and the plans. Purser picks a tier for each task and always runs its newest model: Haiku for simple and operational work, Sonnet for ordinary work, Opus for important work and plans.”

Once coder, mode, model and effort are settled, reuse the first detection to ask fallback (Codex/OpenCode/agy/Cursor only), reviewer, free small-job models (OpenCode detected only), then any pending maintenance, automatic compaction and apply permission questions. Fill each form with up to four of these questions in that order, skipping ineligible questions.

Project `roles.toml` defaults to enforcing delegation of main Claude's non-trivial
code edits when a non-Claude coder is selected. `[roles] enforce_delegation = false`
opts this project out; see `docs/PLUGIN.md` for scope and fail-open exemptions.

Fallback: EN **⚓ Which coder should take over if the primary coder runs out of quota or fails? You will be asked before each switch.** TR: “⚓ Ana kodlayıcının kotası dolar ya da çalışmazsa hangi kodlayıcıya geçilsin? Geçmeden önce her seferinde sana sorulur.” Offer working detected coders by model name, excluding the selected primary model. Fallback supports Codex, Claude, OpenCode and agy. “No fallback” first, unmarked. Selection: `--fallback-agent AGENT --fallback-model MODEL`; No fallback: neither flag. Never offer for Claude primary.

Reviewer:
EN: ⚓ **Who should review the coder's work (reviewer)?** *We recommend a reviewer independent of the coder and Claude. Any installed reviewer listed here can run by default; when `[review].require_different_family = true`, choose a different model family. You can turn review off or switch later with `/purser:reviewer`.* Other / just write your model choice
TR: ⚓ **Kodlayıcının işini kim incelesin (inceleyici)?** *Kodlayıcıdan ve Claude'dan bağımsız bir inceleyici öneriyoruz. Varsayılan olarak kurulu herhangi bir agent inceleyebilir; `[review].require_different_family = true` ise farklı bir model ailesi seç. İncelemeyi kapatabilir veya sonra `/purser:reviewer` ile değiştirebilirsin.* Diğer / model seçimini yazman yeterli
Show `reviewer_options` by model/effort (e.g. **gpt-6.1-sol · low**) plus Off; independent first, recommended; never recommend same-family. Off:
- EN **Off:** *no independent review; Claude reviews alone.*
- TR **Kapalı:** *bağımsız inceleme yok; Claude tek başına inceler.*
Pass `--reviewer AGENT --reviewer-model MODEL`, adding `--reviewer-effort EFFORT` if provided; Off: `--reviewer none`.

Small jobs: “Turn it on” recommended; `--opencode-mechanical` / `--no-opencode-mechanical`.
EN: ⚓ **Free models for small chores** *Counting, status checks and summaries can run on OpenCode's free models, so they cost no quota. Each chore goes to the free model with the best record in your projects; if that model fails or is unavailable, the next one takes over. Purser scores every result (passed review and tests or not) and ranks the models by their last 20 results. When a new free model appears, Purser races it against the leader: now and then it reruns a finished chore on the new model in the background, and after five results the newcomer joins the ranking. Your work is never touched. Turn it on?*
TR: ⚓ **Küçük işler için ücretsiz modeller** *Sayım, durum kontrolü ve özet gibi işler OpenCode'un ücretsiz modelleriyle çalışabilir, kota harcamaz. Her iş, projelerinde en iyi sonucu vermiş ücretsiz modele gider; o model başarısız olur ya da yanıt vermezse sıradaki devralır. Purser her sonucu puanlar (inceleme ve testlerden geçti mi), modelleri son 20 sonuçlarına göre sıralar. Yeni bir ücretsiz model gelince Purser onu öndeki modelle yarıştırır: ara sıra bitmiş bir işi arka planda yeni modelde tekrar çalıştırır, beş sonuçtan sonra yeni model sıralamaya girer. Senin işine hiç dokunulmaz. Açayım mı?*

Project questions: trust and scaffold `.orchestrator/profile.toml` (No first, unmarked; yes only: `--trust` / `--scaffold-profile`). Include Ponytail once if repo empty or UI framework in package.json or .tsx/.vue/.svelte/.html files, and no AGENTS.md/.orchestrator decision (No first, unmarked): “⚓ Building UI or web screens? Purser can switch on Ponytail: shortest working code, no needless abstractions, noticeably fewer tokens on UI work. Turn it on for this project?” Yes: after successful apply, copy `${CLAUDE_PLUGIN_ROOT}/addons/ponytail/ponytail.md` to `.orchestrator/ponytail.md`; add exact line to AGENTS.md (create if absent):
> Before writing code, read `.orchestrator/ponytail.md`. The repository contract and the task's acceptance criteria outrank it.
No: do nothing.

Maintenance: “Turn it on” recommended; `--maintenance` / `--no-maintenance`. `<coder>` = chosen model name. Codex/agy/Claude/OpenCode free: subscription receipt; OpenCode Zen paid models: API-credit receipt. For OpenCode Go models, say the scan uses the OpenCode Go subscription. For an OpenCode short name, say the scan uses the selected model's quota or credit.
EN: ⚓ **Purser can keep this project tidy in the background.** *When you are idle it runs read-only scans with your coder (<coder>) on its subscription, never a paid API and never during a job:*
- *cleanup candidates (dead code, stale files)*
- *missing tests and the project's test coverage*
- *a short report; nothing is changed*
*Turn it on? You can change it anytime with `/purser:optimize`.*
TR: ⚓ **Purser bu projeyi arka planda düzenli tutabilir.** *Sen boştayken kodlayıcınla (<coder>) aboneliği üzerinden yalnızca okuma yapan taramalar çalıştırır; ücretli API kullanmaz, iş çalışırken devreye girmez:*
- *temizlenebilecekler (ölü kod, eskimiş dosyalar)*
- *eksik testler ve proje test kapsaması*
- *kısa bir rapor; hiçbir şey değiştirilmez*
*Açayım mı? İstediğin zaman `/purser:optimize` ile değiştirebilirsin.*
Paid OpenCode replaces first italic line with:
EN: *When you are idle it runs read-only scans with your coder (<coder>), which uses its API credit, never during a job:*
TR: *Sen boştayken kodlayıcınla (<coder>) yalnızca okuma yapan taramalar çalıştırır; bu, API kredisini kullanır; iş çalışırken devreye girmez:*
If maintenance was turned on and apply did not report it skipped, run synchronous `maintenance run cleanup --repo "<repository-root>"` after the check. Read the printed report path; show finding count, top five findings/evidence in a table and full report path. On failure show error receipt and stop.

Auto-compaction, any coder: On first, recommended, then Off; `--auto-compact` / `--no-auto-compact`.
EN: ⚓ **Automatic compaction** *When this conversation passes about 250K tokens, Purser saves a handoff (decisions, open work and the next step), runs /compact for you and picks the task back up by itself, so every later message costs far less. It applies to all your projects. You can turn it off anytime with `/purser:auto-compact off`.*
TR: ⚓ **Otomatik sıkıştırma** *Sohbet yaklaşık 250 bin tokenı geçince Purser bir devir notu kaydeder (kararlar, açık işler ve sonraki adım), senin yerine /compact çalıştırır ve işe kendiliğinden kaldığı yerden devam eder; sonraki her mesaj çok daha ucuza gelir. Tüm projelerinde geçerlidir. İstediğin zaman `/purser:auto-compact off` ile kapatabilirsin.*

Apply permission, any coder: Allow first and recommended, then Not now; `--apply-permission` / `--no-apply-permission`.
EN: ⚓ **Let Purser apply accepted changes in auto mode?** *Claude Code's auto-mode classifier blocks `codex_apply`, the step that copies a change you accepted into your project. Allowing it adds one permission rule for that tool to your Claude Code settings. Without it, accepted changes wait for you to apply them by hand.*
TR: ⚓ **Purser kabul ettiğin değişiklikleri oto modda uygulayabilsin mi?** *Claude Code'un oto mod sınıflandırıcısı, kabul ettiğin bir değişikliği projene kopyalayan `codex_apply` adımını engelliyor. İzin verirsen Claude Code ayarlarına yalnızca bu araç için bir izin kuralı eklenir. İzin vermezsen kabul ettiğin değişiklikler, sen elle uygulayana kadar bekler.*

Once all answers are in, run `init --apply --json --coder CODER --reviewer AGENT` directly with all selected flags. On success, finish any selected Ponytail setup and run the same bundled binary with `check` (the `/purser:check` operation). Show the result and a one-line applied summary with coder, reviewer, mode if chosen and enabled options. Use the returned `resolved_model` for a short model name and report any skipped options. If apply JSON has `"scope": "project"`, say the roles were saved for this project only.

EN summary: “Applied · Coder {coder} · Reviewer {reviewer} · Mode {mode}”
TR summary: “Uygulandı · Kodlayıcı {coder} · İnceleyici {reviewer} · Mod {mode}”

Offer `/purser:optimize` in one sentence as a ⚓ receipt. Never hand-edit `~/.orchestrator/config.toml` or `.orchestrator/profile.toml`. If detection or apply fails, show the error in one ⚓ receipt and stop.
