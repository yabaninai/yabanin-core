#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
set -eu

: "${1:?missing image payload directory}" "${SOURCE_DATE_EPOCH:?missing image epoch}"
if [ -L "$1" ] || [ -L packs ] || [ -L packs/residency ] || [ -L packs/verticals ] || [ -L packs/emissions ]; then
    echo "Expected local gateway pack directories" >&2
    exit 1
fi
packs=$1/packs
mkdir "$packs"
mkdir "$packs/residency" "$packs/verticals" "$packs/emissions"
chmod 0755 "$packs" "$packs/residency" "$packs/verticals" "$packs/emissions"

for name in residency/sg_pdpa_mas.json residency/in_dpdp_rbi.json residency/id_pdp.json residency/jp_appi.json \
            verticals/carbon_brsr.json verticals/defense_itar.json verticals/education_ferpa.json \
            verticals/finance_rbi.json verticals/halal_bpjph.json verticals/healthcare_phi.json \
            verticals/legal_privilege.json emissions/emission_factors_synthetic.json; do
    src=packs/$name
    if [ ! -f "$src" ] || [ -L "$src" ]; then
        echo "Expected regular gateway pack file: $src" >&2
        exit 1
    fi
    cp "$src" "$packs/$name"
    chmod 0644 "$packs/$name"
done

cd "$packs"
sha256sum -c - <<'PINS'
cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b  residency/sg_pdpa_mas.json
ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076  residency/in_dpdp_rbi.json
f120fc23fddc4605b005c070431f23f43cb6962333a550f683db24a0bbf363ac  residency/id_pdp.json
4fff0116294dbf2715857de8992f60249673c2b37e012be7597f958f6d1b0b5e  residency/jp_appi.json
2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012  verticals/carbon_brsr.json
b224f158a2c01a960da5c256978ec779bf97767a1860a76e61947c1d12419a29  verticals/defense_itar.json
67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612  verticals/education_ferpa.json
08d62e661c549f412d62fe4f11a7d0c3767f63d42fa34aebfeec6a685238bc2f  verticals/finance_rbi.json
fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3  verticals/halal_bpjph.json
82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767  verticals/healthcare_phi.json
3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424  verticals/legal_privilege.json
098f9675668cb40fff179dad5670a234af453c1725170ef57af9ce866ca7fb99  emissions/emission_factors_synthetic.json
PINS
touch -h -d "@${SOURCE_DATE_EPOCH}" . residency residency/*.json verticals verticals/*.json emissions emissions/*.json
