export function networkAddressCount(cidr: string): bigint {
  const [address, bits] = cidr.split("/");
  if (address.includes(":") || !/^(?:[0-9]|[12][0-9]|3[0-2])$/.test(bits)) return BigInt(0);
  return BigInt(1) << BigInt(32 - Number(bits));
}
