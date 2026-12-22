# Gerador do DANFSe (código da Receita Federal)

Cópia do núcleo de https://github.com/ReceitaFederal/calculadora-rtc-gerador-danfse, commit
`8d79e6b2f7fad6375340afcb51c85ed370c64a14`, licença MIT (`LICENSE`). O original guarda tudo em
`internal/`, por isso não dá para importar como biblioteca. O servidor HTTP, a telemetria e o
WebAssembly dele ficaram de fora.

## O que mudou em relação ao original

- Caminhos de importação; `utils/utils_string` virou `utilstr`.
- `cStat` e `ambGer` usam as descrições do XSD oficial. O original imprimia "Ambiente de
  Homologação" em toda nota gerada pelo Sistema Nacional, inclusive em produção.
- `regApTribSN` = 3 ganhou descrição.
- `pTotTribSN` (ME/EPP do Simples) aparece nos totais aproximados. O original imprimia R$ 0,00.
  Sem total no XML, sai traço, também no lugar de R$ 0,00.
- O logotipo foi reduzido de 1920 para 640 px (cerca de 400 dpi no papel): o tamanho original
  custava 300 ms de compressão por PDF.
- Texto livre: quebra de linha vira espaço (as palavras saíam coladas) e acento decomposto é
  recomposto.
- A última linha da descrição não é mais cortada por erro de arredondamento.
- Cabeçalho: município emissor (`xLocEmi`), sem passar da borda e omitido no item 99.
- `xOutInf` é lido de `infNFSe`, onde o XSD o coloca.
- A chave perde só o prefixo "NFS", não a sequência no meio dela.
- Funções sem uso foram removidas, para o `staticcheck` passar.
- Leiaute 1.02: `finNFSe`, `indDest` e `dest` são lidos de `infDPS`, com o grupo `IBSCBS` do
  1.01 como alternativa.

Ao atualizar a cópia, reaplique estes itens; os testes em `../danfse_test.go` cobram cada um.
