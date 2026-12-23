<#
.SYNOPSIS
    Compila o contexto do projeto AutoChamados (Go 1.26) em um unico arquivo .txt.

.DESCRIPTION
    Gera dois blocos no arquivo de saida:
      1) Mapa visual da estrutura de diretorios/arquivos do repositorio.
      2) Stream com o conteudo integral dos arquivos relevantes (codigo, testes,
         manifestos, documentacao e config de exemplo sanitizada).

    Exclusoes aplicadas automaticamente:
      - Credenciais/segredos : config.json, processed.json, .env*, *.key, *.pem, *.pfx, *.secret
      - Estado de runtime    : data/, badger/, *.db, *.sst, *.vlog, *.log
      - Artefatos/build      : *.exe, *.dll, bin/, obj/, vendor/, node_modules/, *.docx, *.pdf
      - Dumps gerados        : dry_run_*.json, context_output.txt, go_context_output.txt
      - Metalinguagem        : este script e o builder Go legado (tools/context_builder.go)

.PARAMETER Output
    Nome (ou caminho) do arquivo gerado. Padrao: go_context_output.txt

.PARAMETER MaxFileSizeKB
    Trava de seguranca por arquivo (evita arrastar dumps massivos). Padrao: 512

.EXAMPLE
    powershell -NoProfile -ExecutionPolicy Bypass -File .\context_builder.ps1

.EXAMPLE
    .\context_builder.ps1 -Output contexto_enxuto.txt -MaxFileSizeKB 256
#>
[CmdletBinding()]
param(
    [string]$Output = 'go_context_output.txt',
    [int]$MaxFileSizeKB = 512
)

$ErrorActionPreference = 'Stop'

# Raiz = pasta do script (permite executar de qualquer diretorio). Fallback para o CWD.
$root = if ($PSScriptRoot) { $PSScriptRoot } else { (Get-Location).Path }

$outPath = if ([System.IO.Path]::IsPathRooted($Output)) { $Output } else { Join-Path $root $Output }
$outName = [System.IO.Path]::GetFileName($outPath)
$maxBytes = [int64]$MaxFileSizeKB * 1KB

# ---------------------------------------------------------------------------
# Listas de exclusao
# ---------------------------------------------------------------------------

# Diretorios ignorados em qualquer nivel da arvore (nunca sao enumerados)
$ignoreDirs = @(
    '.git', '.vs', '.vscode', '.idea', '.go_tmp',
    'bin', 'obj', 'packages', 'vendor', 'node_modules',
    'TestResults', 'dumps', 'temp_dumps', 'tests',
    'data', 'badger'
)

# Arquivos ignorados pelo nome exato
$ignoreFiles = @(
    'config.json',        # credenciais reais (token Chatwoot, usuario/senha ERP, API key)
    'processed.json',     # cache legado de runtime
    'context_output.txt', # dumps anteriores
    'go_context_output.txt',
    'vb_context_output.txt',
    'cs_context_output.txt',
    $outName,             # evita recursao quando -Output e customizado
    'context_builder.ps1',
    'context_builder.go',
    '.env',
    '.env.local'
)

# Arquivos ignorados por padrao (glob)
$ignoreFilePatterns = @(
    '*.exe', '*.exe~', '*.dll', '*.so', '*.dylib', '*.test', '*.out',
    '*.log', '*.db', '*.sst', '*.vlog', '*.badger', '*.mem',
    '*.docx', '*.doc', '*.pdf', '*.zip', '*.7z', '*.rar',
    '*.png', '*.jpg', '*.jpeg', '*.ico', '*.gif',
    'dry_run_*.json', 'atendimentos_*.json',
    '*.secret', '*.key', '*.pem', '*.pfx', '*.p12',
    '.DS_Store', 'Thumbs.db'
)

# Extensoes relevantes para Go 1.26 / BadgerDB / cron / tooling PowerShell
$exts = @(
    '.go', '.mod', '.sum',
    '.md', '.json', '.yml', '.yaml', '.toml',
    '.ps1', '.sql', '.sh', '.bat', '.cmd'
)

# Arquivos sem extensao (ou com ponto inicial) que devem entrar no contexto
$extlessFiles = @(
    '.gitignore', '.gitattributes', '.clinerules', '.dockerignore',
    'Dockerfile', 'Makefile'
)

# ---------------------------------------------------------------------------
# Filtro e coleta
# ---------------------------------------------------------------------------

function Test-Ignored {
    param(
        [System.IO.FileSystemInfo]$Item,
        [string]$Root
    )

    $rel = $Item.FullName.Substring($Root.Length).TrimStart('\')
    $parts = @($rel -split '\\')

    # Pastas ignoradas em qualquer nivel do caminho
    if ($parts.Count -gt 1) {
        foreach ($parent in $parts[0..($parts.Count - 2)]) {
            if ($ignoreDirs -contains $parent) { return $true }
        }
    }

    if ($ignoreDirs -contains $Item.Name) { return $true }
    if ($ignoreFiles -contains $Item.Name) { return $true }

    foreach ($pattern in $ignoreFilePatterns) {
        if ($Item.Name -like $pattern) { return $true }
    }

    return $false
}

$items = New-Object System.Collections.Generic.List[System.IO.FileSystemInfo]

function Collect-ProjectItems {
    param([string]$Path)

    # Get-ChildItem por nivel: diretorios ignorados nunca sao percorridos
    foreach ($child in (Get-ChildItem -LiteralPath $Path -Force -ErrorAction SilentlyContinue)) {
        if (Test-Ignored -Item $child -Root $root) { continue }

        [void]$items.Add($child)

        if ($child.PSIsContainer) {
            Collect-ProjectItems -Path $child.FullName
        }
    }
}

Write-Host "Compilando contexto do AutoChamados..." -ForegroundColor Cyan
Write-Host "Raiz: $root" -ForegroundColor DarkGray

Collect-ProjectItems -Path $root

$records = foreach ($item in $items) {
    $rel = $item.FullName.Substring($root.Length).TrimStart('\') -replace '\\', '/'
    [pscustomobject]@{
        FullName = $item.FullName
        Rel      = $rel
        IsDir    = [bool]$item.PSIsContainer
        Length   = if ($item.PSIsContainer) { [int64]0 } else { [int64]$item.Length }
    }
}

# Ordenacao estavel: prefixo curto primeiro, garantindo pais antes dos filhos na arvore
$records = @($records | Sort-Object -Property { $_.Rel.ToLowerInvariant() })

# ---------------------------------------------------------------------------
# Bloco 1: mapa de arquitetura
# ---------------------------------------------------------------------------

$sb = [System.Text.StringBuilder]::new()
[void]$sb.AppendLine('==================================================')
[void]$sb.AppendLine('AUTOCHAMADOS PROJECT ARCHITECTURE STRUCTURE MAP')
[void]$sb.AppendLine('==================================================')
[void]$sb.AppendLine("Gerado em : $(Get-Date -Format 'yyyy-MM-dd HH:mm:ss')")
[void]$sb.AppendLine("Raiz      : $root")
[void]$sb.AppendLine('Exclusoes : credenciais (config.json, processed.json, .env*), runtime (data/, badger, *.db, *.log),')
[void]$sb.AppendLine('            binarios (*.exe, *.dll, bin/, obj/), dumps (dry_run_*.json, context_output.txt)')
[void]$sb.AppendLine('')

foreach ($rec in $records) {
    $depth = ($rec.Rel -split '/').Count - 1
    $indent = '  ' * $depth
    $leaf = $rec.Rel.Split('/')[-1]
    $suffix = if ($rec.IsDir) { '/' } else { '' }
    [void]$sb.AppendLine("$indent|- $leaf$suffix")
}

# ---------------------------------------------------------------------------
# Bloco 2: stream de conteudo dos arquivos relevantes
# ---------------------------------------------------------------------------

[void]$sb.AppendLine('')
[void]$sb.AppendLine('==================================================')
[void]$sb.AppendLine('SOURCE LOGIC FILES CONTENT STREAM')
[void]$sb.AppendLine('==================================================')
[void]$sb.AppendLine('')

$packaged = New-Object System.Collections.Generic.List[string]
$oversized = New-Object System.Collections.Generic.List[string]
$readErrors = New-Object System.Collections.Generic.List[string]
$totalBytes = [int64]0

foreach ($rec in ($records | Where-Object { -not $_.IsDir })) {
    $name = [System.IO.Path]::GetFileName($rec.FullName)
    $ext = [System.IO.Path]::GetExtension($name).ToLowerInvariant()

    $isRelevant = ($exts -contains $ext) -or ($extlessFiles -contains $name)
    if (-not $isRelevant) { continue }

    # Trava de seguranca contra dumps/JSONs massivos
    if ($rec.Length -gt $maxBytes) {
        Write-Host ("Ignorado (> {0} KB): {1}" -f $MaxFileSizeKB, $rec.Rel) -ForegroundColor Yellow
        [void]$oversized.Add($rec.Rel)
        continue
    }

    Write-Host "Empacotando: $($rec.Rel)" -ForegroundColor DarkGray
    [void]$sb.AppendLine("--- START OF FILE REFERENCE: $($rec.Rel) ---")

    try {
        $content = [System.IO.File]::ReadAllText($rec.FullName, [System.Text.Encoding]::UTF8)
        [void]$sb.AppendLine($content.TrimEnd("`r", "`n"))
        $totalBytes += $rec.Length
    }
    catch {
        [void]$sb.AppendLine("// Falha ao ler o arquivo: $($_.Exception.Message)")
        [void]$readErrors.Add($rec.Rel)
    }

    [void]$sb.AppendLine("--- END OF FILE REFERENCE: $($rec.Rel) ---")
    [void]$sb.AppendLine('')
    [void]$packaged.Add($rec.Rel)
}

# ---------------------------------------------------------------------------
# Resumo + escrita do arquivo
# ---------------------------------------------------------------------------

[void]$sb.AppendLine('==================================================')
[void]$sb.AppendLine('SUMMARY')
[void]$sb.AppendLine('==================================================')
[void]$sb.AppendLine("Arquivos empacotados : $($packaged.Count)")
[void]$sb.AppendLine("Bytes de conteudo    : $totalBytes")
[void]$sb.AppendLine("Ignorados por tamanho: $($oversized.Count)")
[void]$sb.AppendLine("Falhas de leitura    : $($readErrors.Count)")

if ($oversized.Count -gt 0) {
    [void]$sb.AppendLine('')
    [void]$sb.AppendLine('Ignorados por tamanho:')
    foreach ($rel in $oversized) { [void]$sb.AppendLine("  - $rel") }
}

if ($readErrors.Count -gt 0) {
    [void]$sb.AppendLine('')
    [void]$sb.AppendLine('Falhas de leitura:')
    foreach ($rel in $readErrors) { [void]$sb.AppendLine("  - $rel") }
}

[System.IO.File]::WriteAllText($outPath, $sb.ToString(), [System.Text.UTF8Encoding]::new($false))

$outLength = (Get-Item -LiteralPath $outPath).Length
Write-Host ''
Write-Host "Concluido: $outPath" -ForegroundColor Green
Write-Host ("{0} arquivo(s) empacotado(s) | {1:N1} KB de conteudo | arquivo gerado: {2:N1} KB" -f `
        $packaged.Count, ($totalBytes / 1KB), ($outLength / 1KB)) -ForegroundColor Green
